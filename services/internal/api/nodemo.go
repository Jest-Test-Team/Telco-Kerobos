//go:build !demo

package api

import "net/http"

// demoRoutes: without the demo tag there is no inbox, so /v1/demo/inbox is 404.
func (a *API) demoRoutes(*http.ServeMux) {}
