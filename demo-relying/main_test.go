package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"demo-relying/internal/telcoguard"
)

// Every package the programs and their tests are built from must be the
// standard library, this module or one of the listed modules. Anything else,
// TelcoGuard's packages included, fails.
func TestDependencies(t *testing.T) {
	allowed := map[string]bool{
		"demo-relying":                   true,
		"github.com/jackc/pgx/v5":        true,
		"github.com/jackc/puddle/v2":     true,
		"github.com/jackc/pgpassfile":    true,
		"github.com/jackc/pgservicefile": true,
		"golang.org/x/sync":              true,
		"golang.org/x/text":              true,
	}
	cmd := exec.Command("go", "list", "-deps", "-test", "-json=ImportPath,Standard,Module", "./...")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	n := 0
	for {
		var p struct {
			ImportPath string
			Standard   bool
			Module     *struct {
				Path    string
				Replace *struct{ Path string }
			}
		}
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		n++
		if strings.Contains(strings.ToLower(p.ImportPath), "telcoguard") && !strings.HasPrefix(p.ImportPath, "demo-relying/internal/telcoguard") {
			t.Errorf("TelcoGuard package: %s", p.ImportPath)
		}
		if p.Standard {
			continue
		}
		// The generated test mains have no module.
		if p.Module == nil {
			if !strings.HasSuffix(p.ImportPath, ".test") {
				t.Errorf("package without a module: %s", p.ImportPath)
			}
			continue
		}
		if !allowed[p.Module.Path] || p.Module.Replace != nil {
			t.Errorf("dependency not allowed: %s (module %s)", p.ImportPath, p.Module.Path)
		}
	}
	if n < 20 {
		t.Fatal("dependency list is implausibly short")
	}
}

func TestLoopbackOnly(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:8090", "[::1]:8090"} {
		if err := checkListen(ok); err != nil {
			t.Error(ok, err)
		}
	}
	for _, bad := range []string{":8090", "0.0.0.0:8090", "[::]:8090", "192.168.1.2:8090", "example.com:80", "localhost:8090"} {
		if checkListen(bad) == nil {
			t.Error("accepted", bad)
		}
	}
	for _, ok := range []string{"http://127.0.0.1:8080", "http://localhost:8080", "https://telcoguard.example"} {
		if err := telcoguard.CheckBaseURL(ok); err != nil {
			t.Error(ok, err)
		}
	}
	for _, bad := range []string{"http://telcoguard.example", "http://10.0.0.1", "ftp://127.0.0.1", "telcoguard"} {
		if telcoguard.CheckBaseURL(bad) == nil {
			t.Error("accepted", bad)
		}
	}
}
