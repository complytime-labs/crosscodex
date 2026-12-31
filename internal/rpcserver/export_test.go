package rpcserver

import "time"

// ExportTimeouts returns s's read-header and idle timeouts.
func ExportTimeouts(s *Server) (readHeader, idle time.Duration) {
	return s.httpServer.ReadHeaderTimeout, s.httpServer.IdleTimeout
}
