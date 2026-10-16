// gufo-webui: single-binary web chat UI for a gufo (OpenAI-compatible)
// inference server.
//
// It serves the llama.cpp chat UI (embedded from ./ui) and reverse-proxies
// the API calls the UI makes (/v1/*, /props, /health) to the upstream gufo
// server, e.g. the one running in podman on :8999. Because UI and API share
// one origin there are no CORS issues, and the upstream API key (if any) can
// be injected server-side so it never appears in the browser.
package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"flag"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// defaultModel caches the first id from upstream /v1/models. gufo requires a
// ?model= query parameter on /props, while llama-server (and the llama.cpp
// UI's expectations) allow omitting it; we fill in the served model.
func defaultModel(target *url.URL, apiKey string) string {
	req, err := http.NewRequest("GET", target.String()+"/v1/models", nil)
	if err != nil {
		return ""
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.NewDecoder(resp.Body).Decode(&payload) != nil || len(payload.Data) == 0 {
		return ""
	}
	return payload.Data[0].ID
}

//go:embed all:ui
var embeddedUI embed.FS

func main() {
	listen := flag.String("listen", "127.0.0.1:3000", "address to listen on")
	upstream := flag.String("upstream", "http://127.0.0.1:8999", "gufo server base URL")
	apiKey := flag.String("api-key", "", "Bearer token to inject on upstream requests (optional)")
	flag.Parse()

	target, err := url.Parse(*upstream)
	if err != nil {
		log.Fatalf("invalid --upstream: %v", err)
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = target.Host
			if *apiKey != "" {
				r.Out.Header.Set("Authorization", "Bearer "+*apiKey)
			}
			// SSE streams must flush through immediately.
			r.Out.Header.Del("Accept-Encoding")
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			log.Printf("upstream error: %v", err)
			_, _ = w.Write([]byte(`{"error":{"type":"proxy_error","message":"gufo server unreachable"}}`))
		},
	}

	uiFS, err := fs.Sub(embeddedUI, "ui")
	if err != nil {
		log.Fatalf("embedded ui missing: %v", err)
	}
	fileServer := http.FileServer(http.FS(uiFS))

	var (
		modelMu     sync.Mutex
		cachedModel string
		modelAt     time.Time
	)
	servedModel := func() string {
		modelMu.Lock()
		defer modelMu.Unlock()
		if cachedModel == "" || time.Since(modelAt) > time.Minute {
			if m := defaultModel(target, *apiKey); m != "" {
				cachedModel, modelAt = m, time.Now()
			}
		}
		return cachedModel
	}

	// injectDefaultModel adds `"model": <served>` to a JSON /v1 POST body
	// when the key is missing or empty. llama-server defaults to its loaded
	// model and the llama.cpp UI relies on that; gufo requires the field.
	injectDefaultModel := func(r *http.Request) {
		if r.Method != http.MethodPost || r.Body == nil {
			return
		}
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal(body, &payload) != nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
			return
		}
		if raw, ok := payload["model"]; ok && string(raw) != `""` && string(raw) != "null" {
			r.Body = io.NopCloser(bytes.NewReader(body))
			return
		}
		m := servedModel()
		if m == "" {
			r.Body = io.NopCloser(bytes.NewReader(body))
			return
		}
		payload["model"] = json.RawMessage(strconv.Quote(m))
		rebuilt, err := json.Marshal(payload)
		if err != nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(rebuilt))
		r.ContentLength = int64(len(rebuilt))
		r.Header.Set("Content-Length", strconv.Itoa(len(rebuilt)))
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1", strings.HasPrefix(r.URL.Path, "/v1/"),
			r.URL.Path == "/props", r.URL.Path == "/health":
			if r.URL.Path == "/v1/props" {
				r.URL.Path = "/props"
			}
			if r.URL.Path == "/props" && r.URL.Query().Get("model") == "" {
				if m := servedModel(); m != "" {
					q := r.URL.Query()
					q.Set("model", m)
					r.URL.RawQuery = q.Encode()
				}
			}
			if strings.HasPrefix(r.URL.Path, "/v1/") {
				injectDefaultModel(r)
			}
			proxy.ServeHTTP(w, r)
		default:
			if r.URL.Path == "/" {
				w.Header().Set("Cache-Control", "no-cache")
			} else if strings.HasPrefix(r.URL.Path, "/_app/immutable/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			fileServer.ServeHTTP(w, r)
		}
	})

	log.Printf("gufo-webui listening on http://%s (upstream %s)", *listen, target)
	if err := http.ListenAndServe(*listen, handler); err != nil {
		log.Fatal(err)
	}
}
