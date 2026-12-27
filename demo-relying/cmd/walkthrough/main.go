// Command walkthrough plays the web app of architecture 4.4 against a running
// mock TelcoGuard and a running demo relying service: it begins a pretend
// payment, verifies a fictional number with a code from the demo inbox, and
// asks the relying service to finish.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"demo-relying/internal/telcoguard"
)

var client = telcoguard.NewHTTPClient()

func call(ctx context.Context, method, url, key string, headers map[string]string, in any, want int) (map[string]any, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != want {
		return nil, fmt.Errorf("%s %s answered %d: %s", method, url, resp.StatusCode, data)
	}
	var out map[string]any
	return out, json.Unmarshal(data, &out)
}

func main() {
	log.SetFlags(0)
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	phone := flag.String("phone", "+447700900123", "a fictional number (Ofcom drama range by default)")
	scenario := flag.String("scenario", "", "a demo_scenario of the mock provider")
	amount := flag.Int64("amount", 12500, "pretend amount in minor units")
	flag.Parse()

	base := strings.TrimRight(os.Getenv("TELCOGUARD_URL"), "/")
	webKey := os.Getenv("TELCOGUARD_WEB_API_KEY") // the "web" key: verifications and demo inbox
	relyingURL := os.Getenv("RELYING_URL")
	if relyingURL == "" {
		relyingURL = "http://127.0.0.1:8090"
	}
	if base == "" || webKey == "" {
		return errors.New("set TELCOGUARD_URL and TELCOGUARD_WEB_API_KEY")
	}
	for _, u := range []string{base, relyingURL} {
		if err := telcoguard.CheckBaseURL(u); err != nil {
			return fmt.Errorf("%s: %w", u, err)
		}
	}

	begun, err := call(ctx, "POST", relyingURL+"/payments", "", nil,
		map[string]any{"amount_minor": *amount, "currency": "GBP", "payee": "merchant_ref_42"}, 201)
	if err != nil {
		return err
	}
	fmt.Println(begun["notice"])
	txnID, _ := begun["txn_id"].(string)
	fmt.Println("payment:", txnID)

	secret := sha256.Sum256([]byte(rand.Text()))
	binding := base64.RawURLEncoding.EncodeToString(secret[:])
	start := map[string]any{
		"phone_number": *phone, "methods": []string{"sms_otp"}, "purpose": begun["purpose"],
		"audience": begun["audience"], "transaction": begun["transaction"], "session_binding": binding,
		"initiator_ref": "usr_demo", "end_user_ip": "203.0.113.7",
	}
	if *scenario != "" {
		start["demo_scenario"] = *scenario
	}
	idem := func() map[string]string {
		return map[string]string{"Idempotency-Key": rand.Text(), "TG-Session-Binding": binding}
	}
	view, err := call(ctx, "POST", base+"/v1/verifications", webKey, idem(), start, 201)
	if err != nil {
		return err
	}
	vrf, _ := view["verification_id"].(string)
	fmt.Println("verification:", vrf, "status:", view["status"])
	// Stored with the payment as soon as it exists; finish accepts no other.
	if _, err := call(ctx, "POST", relyingURL+"/payments/"+txnID+"/verification", "", nil,
		map[string]any{"verification_id": vrf}, 200); err != nil {
		return err
	}

	if view["status"] == "code_available" {
		view, err = call(ctx, "POST", base+"/v1/verifications/"+vrf+"/code", webKey, idem(), map[string]any{"channel": "sms"}, 200)
		if err != nil {
			return err
		}
		fmt.Println("status:", view["status"])
		time.Sleep(time.Second)
		inbox, err := call(ctx, "GET", base+"/v1/demo/inbox?verification_id="+vrf, webKey, nil, nil, 200)
		if err != nil {
			return err
		}
		messages, _ := inbox["messages"].([]any)
		if len(messages) == 0 {
			return errors.New("no message in the demo inbox")
		}
		first, _ := messages[0].(map[string]any)
		view, err = call(ctx, "POST", base+"/v1/verifications/"+vrf+"/otp", webKey, idem(),
			map[string]any{"code": first["code"], "end_user_ip": "203.0.113.7"}, 200)
		if err != nil {
			return err
		}
		fmt.Println("status:", view["status"])
	}

	done, err := call(ctx, "POST", relyingURL+"/payments/"+txnID+"/finish", "", nil, map[string]any{"verification_id": vrf}, 200)
	if err != nil {
		return err
	}
	out, _ := json.MarshalIndent(done, "", "  ")
	fmt.Println(string(out))
	fmt.Println("both results as a page:", relyingURL+"/payments/"+txnID)
	return nil
}
