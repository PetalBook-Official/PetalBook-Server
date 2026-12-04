package localapi

import (
	"net/http"
	"strings"
)

// mcpPath is where MCP is served. The engine has no MCP yet; the path is the
// API's all the same, so it answers 404 not_found as the API does and the web
// app never answers it with a page.
const mcpPath = "/mcp"

// HandlesPath says whether a request path is the API's, as opposed to a page of
// the web app.
func HandlesPath(p string) bool {
	return strings.HasPrefix(p, "/api/") || p == mcpPath
}

// WithWebApp sends the paths handles says are the API's to api and everything
// else to the web app. The prefix test, not a ServeMux, so the API sees the
// request path exactly as it would without the app. The page and the API
// share one origin, so the API's own-origin rules already let the page call
// it.
func WithWebApp(api, app http.Handler, handles func(path string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handles(r.URL.Path) {
			api.ServeHTTP(w, r)
			return
		}
		app.ServeHTTP(w, r)
	})
}
