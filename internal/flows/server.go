package flows

import (
	"net/http"
	"time"
)

// HTTPServer serves the flows endpoint at addr. Restate calls over HTTP/2
// without TLS; Railway's health check (GET /health) comes over HTTP/1.1. One
// port serves both.
func HTTPServer(addr string, handler http.Handler) *http.Server {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{Addr: addr, Handler: handler, Protocols: &protocols, ReadHeaderTimeout: 10 * time.Second}
}
