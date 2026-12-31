package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"connectrpc.com/connect"
)

const (
	// maxHealthRequestBytes bounds a Health request, the one RPC a caller
	// with no client certificate may make. HealthRequest has no large field.
	maxHealthRequestBytes = 64 << 10
	// healthBodyTimeout bounds how long that caller may take to send it.
	healthBodyTimeout = 10 * time.Second
	// messageOverheadBytes is the room a request message gets beyond its
	// largest upload, for the other fields and the encoding.
	messageOverheadBytes = 1 << 20
)

// maxMessageBytes is the largest request message a client may send: an upload
// of maxUploadSize, base64-encoded as the JSON codec sends it, and its other
// fields. The upload itself is held to maxUploadSize by the document handlers.
func (s *Service) maxMessageBytes() int {
	return s.maxUploadSize/3*4 + messageOverheadBytes
}

// gateRPC refuses an RPC from a caller with no client certificate before its
// body is read. The auth interceptor would refuse it too, but only after
// Connect has read the whole message into memory. Health stays open to such
// callers, so its body is bounded in size and time instead. A service without
// an authn registry has no auth interceptor and is not gated.
func (s *Service) gateRPC(healthTimeout time.Duration, next http.Handler) http.Handler {
	errWriter := connect.NewErrorWriter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHealthProc(r.URL.Path) {
			if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(healthTimeout)); err != nil {
				s.logger.WarnContext(r.Context(), "cannot bound the time to read a health request", "error", err)
			}
			r.Body = lateBody{ReadCloser: http.MaxBytesReader(w, r.Body, maxHealthRequestBytes), timeout: healthTimeout}
			next.ServeHTTP(w, r)
			return
		}
		if s.authn != nil {
			var reason, message string
			switch {
			case r.TLS == nil:
				reason, message = "no_tls", "TLS required"
			case len(r.TLS.PeerCertificates) == 0:
				reason, message = "auth_failed", "authentication failed"
			}
			if reason != "" {
				s.recordAuthFailure(r.Context(), reason)
				if err := errWriter.Write(w, r, connect.NewError(connect.CodeUnauthenticated, errors.New(message))); err != nil {
					s.logger.DebugContext(r.Context(), "cannot send the authentication error", "error", err)
				}
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// lateBody reports a missed read deadline in its own words. Connect sends the
// caller the text of a body read error, and net/http's names the server's
// internal address.
type lateBody struct {
	io.ReadCloser
	timeout time.Duration
}

func (b lateBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("request body not received within %s", b.timeout))
	}
	return n, err
}
