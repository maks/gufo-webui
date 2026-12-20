// gufo-webui: single-binary web chat UI for OpenAI-compatible inference
// servers.
//
// It serves the llama.cpp chat UI (embedded from ./ui) and reverse-proxies
// the API calls the UI makes (/v1/*, /props, /health) to one or more upstream
// servers, e.g. the gufo server in podman on :8999 and the crucible server on
// :8790. Because UI and API share one origin there are no CORS issues, and
// the upstream API keys (if any) can be injected server-side so they never
// appear in the browser.
//
// With more than one --upstream the UI sees the merged /v1/models list of all
// of them, and every request is routed to the upstream that serves the model
// id in its body (or ?model= for /props). An unknown or missing model id goes
// to the first upstream.
package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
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

// upstreamSpec is one backend server: base URL plus the Bearer token to inject.
// strip holds request fields the upstream rejected with a 400 error param: they
// are removed from later bodies for this upstream only (crucible rejects the
// llama.cpp UI's backend_sampling and friends; gufo accepts them, so gufo's
// set stays empty and loses nothing).
type upstreamSpec struct {
	url    *url.URL
	apiKey string

	mu    sync.Mutex
	strip map[string]bool
}

func (u *upstreamSpec) stripsNothing() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.strip) == 0
}

func (u *upstreamSpec) shouldStrip(field string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.strip[field]
}

func (u *upstreamSpec) addStrip(field string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.strip == nil {
		u.strip = map[string]bool{}
	}
	u.strip[field] = true
}

// strippedBody removes every field this upstream rejected before, or returns
// body unchanged when there is nothing to remove.
func (u *upstreamSpec) strippedBody(body []byte) []byte {
	if u.stripsNothing() {
		return body
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil {
		return body
	}
	changed := false
	for field := range payload {
		if u.shouldStrip(field) {
			delete(payload, field)
			changed = true
		}
	}
	if !changed {
		return body
	}
	rebuilt, err := json.Marshal(payload)
	if err != nil {
		return body
	}
	return rebuilt
}

// cachedList is one upstream's last /v1/models reply, kept for a minute.
type cachedList struct {
	ids     []string
	entries []json.RawMessage
	body    []byte
	at      time.Time
}

const cacheTTL = time.Minute

//go:embed all:ui
var embeddedUI embed.FS

// parseUpstreams splits the comma-separated --upstream value.
func parseUpstreams(value string) ([]*upstreamSpec, error) {
	var specs []*upstreamSpec
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		target, err := url.Parse(part)
		if err != nil {
			return nil, fmt.Errorf("invalid --upstream %q: %v", part, err)
		}
		if target.Scheme == "" || target.Host == "" {
			return nil, fmt.Errorf("invalid --upstream %q: want http://host:port", part)
		}
		specs = append(specs, &upstreamSpec{url: target})
	}
	if len(specs) == 0 {
		return nil, fmt.Errorf("no --upstream given")
	}
	return specs, nil
}

type registry struct {
	specs []*upstreamSpec

	mu     sync.Mutex
	caches map[*upstreamSpec]cachedList
}

// modelsFor returns one upstream's cached /v1/models reply, refetching it when
// older than cacheTTL. A failed refetch keeps the stale cache.
func (reg *registry) modelsFor(u *upstreamSpec) (cachedList, error) {
	reg.mu.Lock()
	cached, has := reg.caches[u]
	reg.mu.Unlock()
	if has && time.Since(cached.at) <= cacheTTL {
		return cached, nil
	}
	req, err := http.NewRequest("GET", u.url.String()+"/v1/models", nil)
	if err != nil {
		return cached, err
	}
	if u.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+u.apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return cached, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return cached, err
	}
	if resp.StatusCode != http.StatusOK {
		return cached, fmt.Errorf("upstream %s: /v1/models returned %d", u.url, resp.StatusCode)
	}
	var payload struct {
		Data []json.RawMessage `json:"data"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return cached, fmt.Errorf("upstream %s: bad /v1/models JSON", u.url)
	}
	ids := make([]string, 0, len(payload.Data))
	for _, raw := range payload.Data {
		var head struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &head) == nil && head.ID != "" {
			ids = append(ids, head.ID)
		}
	}
	fresh := cachedList{ids: ids, entries: payload.Data, body: body, at: time.Now()}
	reg.mu.Lock()
	if reg.caches == nil {
		reg.caches = map[*upstreamSpec]cachedList{}
	}
	reg.caches[u] = fresh
	reg.mu.Unlock()
	return fresh, nil
}

// defaultModel is the first id one upstream serves; "" when it is unreachable.
func (reg *registry) defaultModel(u *upstreamSpec) string {
	cached, err := reg.modelsFor(u)
	if err != nil || len(cached.ids) == 0 {
		return ""
	}
	return cached.ids[0]
}

// reachable reports whether one upstream answered /v1/models recently.
func (reg *registry) reachable(u *upstreamSpec) bool {
	_, err := reg.modelsFor(u)
	return err == nil
}

// firstReachable is the first upstream answering /v1/models, or nil.
func (reg *registry) firstReachable() *upstreamSpec {
	for _, u := range reg.specs {
		if reg.reachable(u) {
			return u
		}
	}
	return nil
}

// pick routes a model id to the upstream that lists it. Unknown or empty ids
// go to the first reachable upstream, so a dead backend never swallows the
// UI's default requests.
func (reg *registry) pick(model string) *upstreamSpec {
	if model != "" {
		for _, u := range reg.specs {
			cached, err := reg.modelsFor(u)
			if err != nil {
				continue
			}
			for _, id := range cached.ids {
				if id == model {
					return u
				}
			}
		}
	}
	if u := reg.firstReachable(); u != nil {
		return u
	}
	return reg.specs[0]
}

// entryFor returns the /v1/models entry one upstream serves for model, or the
// first one when model is unknown or empty.
func (reg *registry) entryFor(u *upstreamSpec, model string) (json.RawMessage, bool) {
	cached, err := reg.modelsFor(u)
	if err != nil || len(cached.entries) == 0 {
		return nil, false
	}
	for _, raw := range cached.entries {
		var head struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &head) == nil && head.ID == model {
			return raw, true
		}
	}
	return cached.entries[0], true
}

// propsShim answers the llama.cpp UI's GET /props for an engine that does not
// implement the route (crucible), built from that engine's /v1/models entry:
// the same shape gufo's LlamaProps returns (gufo src/serving/api/api_routes.cpp).
func propsShim(entry json.RawMessage, model string) ([]byte, error) {
	var m struct {
		ID               string `json:"id"`
		ContextLength    int64  `json:"context_length"`
		MaxModelLen      int64  `json:"max_model_len"`
		SamplingDefaults struct {
			Temperature       float64 `json:"temperature"`
			TopK              int     `json:"top_k"`
			TopP              float64 `json:"top_p"`
			MinP              float64 `json:"min_p"`
			PresencePenalty   float64 `json:"presence_penalty"`
			FrequencyPenalty  float64 `json:"frequency_penalty"`
			RepetitionPenalty float64 `json:"repetition_penalty"`
		} `json:"sampling_defaults"`
		Capabilities struct {
			Vision bool `json:"vision"`
		} `json:"capabilities"`
	}
	if json.Unmarshal(entry, &m) != nil {
		return nil, fmt.Errorf("bad model entry for the /props shim")
	}
	if model == "" {
		model = m.ID
	}
	nctx := m.ContextLength
	if nctx == 0 {
		nctx = m.MaxModelLen
	}
	resp := map[string]any{
		"model":       model,
		"model_alias": m.ID,
		"template":    "",
		"model_info":  map[string]any{},
		"default_generation_settings": map[string]any{
			"n_ctx": nctx,
			"params": map[string]any{
				"temperature":       m.SamplingDefaults.Temperature,
				"top_k":             m.SamplingDefaults.TopK,
				"top_p":             m.SamplingDefaults.TopP,
				"min_p":             m.SamplingDefaults.MinP,
				"seed":              -1,
				"repeat_penalty":    m.SamplingDefaults.RepetitionPenalty,
				"repeat_last_n":     -1,
				"frequency_penalty": m.SamplingDefaults.FrequencyPenalty,
				"presence_penalty":  m.SamplingDefaults.PresencePenalty,
				"max_tokens":        -1,
				"n_predict":         -1,
			},
		},
		"modalities": map[string]any{
			"vision": m.Capabilities.Vision,
			"video":  false,
			"audio":  false,
		},
	}
	return json.Marshal(resp)
}

// removeField deletes one top-level JSON field, or returns nil when the body
// is not a JSON object or the field is not there.
func removeField(body []byte, field string) []byte {
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil {
		return nil
	}
	if _, ok := payload[field]; !ok {
		return nil
	}
	delete(payload, field)
	rebuilt, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return rebuilt
}

// flushCopy streams src into w as it arrives, flushing after every read so
// SSE chunks reach the browser immediately.
func flushCopy(w http.ResponseWriter, src io.Reader) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

type targetKey struct{}

func main() {
	listen := flag.String("listen", "127.0.0.1:3000", "address to listen on")
	upstream := flag.String("upstream", "http://127.0.0.1:8999",
		"comma-separated list of OpenAI-compatible server base URLs; requests route by model id")
	apiKeys := flag.String("api-keys", "",
		"comma-separated Bearer tokens, one per --upstream entry in the same order (optional)")
	apiKey := flag.String("api-key", "",
		"Bearer token for the single-upstream case (optional; prefer -api-keys with several upstreams)")
	flag.Parse()

	specs, err := parseUpstreams(*upstream)
	if err != nil {
		log.Fatal(err)
	}
	keys := strings.Split(*apiKeys, ",")
	if strings.TrimSpace(*apiKeys) == "" && *apiKey != "" {
		keys = []string{*apiKey}
	}
	for i, key := range keys {
		key = strings.TrimSpace(key)
		if i < len(specs) && key != "" {
			specs[i].apiKey = key
		}
	}
	reg := &registry{specs: specs}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			u, _ := r.In.Context().Value(targetKey{}).(*upstreamSpec)
			if u == nil {
				u = specs[0]
			}
			r.SetURL(u.url)
			r.Out.Host = u.url.Host
			if u.apiKey != "" {
				r.Out.Header.Set("Authorization", "Bearer "+u.apiKey)
			}
			// SSE streams must flush through immediately.
			r.Out.Header.Del("Accept-Encoding")
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			log.Printf("upstream error: %v", err)
			_, _ = w.Write([]byte(`{"error":{"type":"proxy_error","message":"upstream server unreachable"}}`))
		},
	}

	uiFS, err := fs.Sub(embeddedUI, "ui")
	if err != nil {
		log.Fatalf("embedded ui missing: %v", err)
	}
	fileServer := http.FileServer(http.FS(uiFS))

	// serveMergedModels answers /v1/models with the union of every reachable
	// upstream's list, so the UI's model picker shows all engines at once.
	serveMergedModels := func(w http.ResponseWriter) {
		var items []json.RawMessage
		for _, u := range specs {
			cached, err := reg.modelsFor(u)
			if err != nil {
				log.Printf("models: %v", err)
				continue
			}
			var payload struct {
				Data []json.RawMessage `json:"data"`
			}
			if json.Unmarshal(cached.body, &payload) != nil {
				continue
			}
			items = append(items, payload.Data...)
		}
		if len(items) == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"type":"proxy_error","message":"no upstream server reachable"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": items})
	}

	// routeV1 POSTs: read the body once, fill in a missing model id, and pick
	// the upstream that serves it.
	routeV1 := func(r *http.Request) (*upstreamSpec, []byte) {
		if r.Method != http.MethodPost || r.Body == nil {
			return reg.pick(""), nil
		}
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return reg.pick(""), nil
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal(body, &payload) != nil {
			return reg.pick(""), body
		}
		model := ""
		if raw, ok := payload["model"]; ok && string(raw) != `""` && string(raw) != "null" {
			if json.Unmarshal(raw, &model) != nil {
				model = ""
			}
		}
		target := reg.pick(model)
		if model == "" {
			// gufo requires the field; llama-server and the UI's expectations
			// allow omitting it, so fill in the first upstream's served model.
			if m := reg.defaultModel(target); m != "" {
				payload["model"] = json.RawMessage(strconv.Quote(m))
				rebuilt, err := json.Marshal(payload)
				if err == nil {
					body = rebuilt
				}
			}
		}
		return target, body
	}

	badGateway := func(w http.ResponseWriter, err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		log.Printf("upstream error: %v", err)
		_, _ = w.Write([]byte(`{"error":{"type":"proxy_error","message":"upstream server unreachable"}}`))
	}

	// forwardV1 sends one /v1 request to its upstream and streams the reply
	// back. When the upstream answers 400 with an error param (crucible names
	// the field it refuses, e.g. the llama.cpp UI's backend_sampling), the
	// field is remembered for that upstream and the request retried without
	// it; nothing has been written to the client yet, so the retry is safe
	// even for streaming requests.
	forwardV1 := func(w http.ResponseWriter, r *http.Request, target *upstreamSpec, body []byte) {
		url := target.url.String() + r.URL.RequestURI()
		for attempt := 0; attempt < 8; attempt++ {
			out := target.strippedBody(body)
			req, err := http.NewRequestWithContext(r.Context(), r.Method, url, bytes.NewReader(out))
			if err != nil {
				badGateway(w, err)
				return
			}
			for k, vs := range r.Header {
				switch strings.ToLower(k) {
				case "host", "content-length", "connection", "accept-encoding":
					continue
				}
				req.Header[k] = vs
			}
			if target.apiKey != "" {
				req.Header.Set("Authorization", "Bearer "+target.apiKey)
			}
			req.ContentLength = int64(len(out))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				badGateway(w, err)
				return
			}
			if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound {
				errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
				resp.Body.Close()
				var apiErr struct {
					Error struct {
						Param string `json:"param"`
					} `json:"error"`
				}
				if resp.StatusCode == http.StatusBadRequest &&
					json.Unmarshal(errBody, &apiErr) == nil &&
					apiErr.Error.Param != "" && !target.shouldStrip(apiErr.Error.Param) {
					if stripped := removeField(out, apiErr.Error.Param); stripped != nil {
						log.Printf("upstream %s refused %q; stripping it for later requests", target.url, apiErr.Error.Param)
						target.addStrip(apiErr.Error.Param)
						body = stripped
						continue
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(resp.StatusCode)
				_, _ = w.Write(errBody)
				return
			}
			for k, vs := range resp.Header {
				switch strings.ToLower(k) {
				case "connection", "transfer-encoding", "keep-alive":
					continue
				}
				w.Header()[k] = vs
			}
			w.WriteHeader(resp.StatusCode)
			flushCopy(w, resp.Body)
			resp.Body.Close()
			return
		}
		badGateway(w, fmt.Errorf("too many field retries against %s", target.url))
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/models" && r.Method == http.MethodGet:
			serveMergedModels(w)
		case r.URL.Path == "/props", r.URL.Path == "/v1/props":
			if r.URL.Path == "/v1/props" {
				r.URL.Path = "/props"
			}
			model := r.URL.Query().Get("model")
			target := reg.pick(model)
			if !reg.reachable(target) {
				if u := reg.firstReachable(); u != nil {
					target = u
				}
			}
			if model == "" {
				if m := reg.defaultModel(target); m != "" {
					q := r.URL.Query()
					q.Set("model", m)
					r.URL.RawQuery = q.Encode()
					model = m
				}
			}
			// Pass the route through when the engine implements it; answer with a
			// synthesized llama.cpp-style props when it does not (404), because
			// the UI treats any /props failure as "server unavailable".
			propsURL := target.url.String() + "/props"
			if r.URL.RawQuery != "" {
				propsURL += "?" + r.URL.RawQuery
			}
			req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, propsURL, nil)
			if err == nil && target.apiKey != "" {
				req.Header.Set("Authorization", "Bearer "+target.apiKey)
			}
			if resp, err := http.DefaultClient.Do(req); err == nil {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusNotFound {
					if entry, ok := reg.entryFor(target, model); ok {
						if shim, err := propsShim(entry, model); err == nil {
							w.Header().Set("Content-Type", "application/json")
							_, _ = w.Write(shim)
							return
						}
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(resp.StatusCode)
				_, _ = w.Write(body)
				return
			}
			proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, target)))
		case r.URL.Path == "/v1", strings.HasPrefix(r.URL.Path, "/v1/"):
			target, body := routeV1(r)
			if body == nil {
				proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, target)))
				return
			}
			forwardV1(w, r, target, body)
		case r.URL.Path == "/health":
			// The UI's connection indicator: healthy when any upstream answers.
			for _, u := range specs {
				req, err := http.NewRequest("GET", u.url.String()+"/health", nil)
				if err != nil {
					continue
				}
				if u.apiKey != "" {
					req.Header.Set("Authorization", "Bearer "+u.apiKey)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					continue
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(resp.StatusCode)
				_, _ = w.Write(body)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"type":"proxy_error","message":"no upstream server reachable"}}`))
		default:
			if r.URL.Path == "/" {
				w.Header().Set("Cache-Control", "no-cache")
			} else if strings.HasPrefix(r.URL.Path, "/_app/immutable/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			}
			fileServer.ServeHTTP(w, r)
		}
	})

	log.Printf("gufo-webui listening on http://%s (upstreams %s)", *listen, strings.Join(func() []string {
		out := make([]string, 0, len(specs))
		for _, u := range specs {
			out = append(out, u.url.String())
		}
		return out
	}(), ", "))
	if err := http.ListenAndServe(*listen, handler); err != nil {
		log.Fatal(err)
	}
}
