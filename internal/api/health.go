package api

import "net/http"

func NewHandler(ready func() bool, service Completer) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", chatHandler(service))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if !ready() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte("ready\n"))
	})
	return mux
}
