package main

import (
	_ "embed"
	"io"
	"net/http"
)

// Only these public assets are mounted; never serve a directory, login file or
// the old shared-chat HTML. No inline scripts, third-party endpoints or CORS.
//
//go:embed ui/index.html
var platformIndex string

//go:embed ui/workspace.js
var workspaceJS string

//go:embed ui/workspace.css
var workspaceCSS string

func servePlatformAsset(w http.ResponseWriter, r *http.Request) bool {
	var body, media string
	switch r.URL.Path {
	case "/":
		body, media = platformIndex, "text/html; charset=utf-8"
	case "/assets/workspace.js":
		body, media = workspaceJS, "text/javascript; charset=utf-8"
	case "/assets/workspace.css":
		body, media = workspaceCSS, "text/css; charset=utf-8"
	default:
		return false
	}
	if !requireMethod(w, r, http.MethodGet) {
		return true
	}
	if r.URL.RawQuery != "" {
		writeAPIError(w, 400, "invalid_request", "页面不接受查询参数", nil)
		return true
	}
	w.Header().Set("Content-Type", media)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	io.WriteString(w, body)
	return true
}
