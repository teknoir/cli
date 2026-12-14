//go:build !unix

package desktop

import (
	"net/http"
)

type loginEnvCache struct{}

func (s *Server) handleExec(w http.ResponseWriter, _ *http.Request) {
	writeJSONError(w, http.StatusNotImplemented, "exec is only supported on Unix")
}
