package main

import (
	"errors"
	"net/http"

	"github.com/cplieger/docker-nut-upsd/internal/upsd"
)

// readyzHandler answers 200 while upsd serves the NUT protocol for the UPS,
// the image's product, and 503 while it does not answer it or once the
// container stops: from the leading program's word or SIGTERM closing stopping, each
// checked before the probe and again before a 200. An ERR reply such as DATA-STALE is
// ready: upsd serves its clients, and the UPS link behind it is /healthz's
// verdict, never readiness's.
func readyzHandler(server upsd.Client, state *leadState, stopping <-chan struct{}) http.Handler {
	leaving := func() bool {
		select {
		case <-stopping:
			return true
		default:
			return state.now().Stopping
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if leaving() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		err := server.Status(r.Context())
		if (err != nil && !errors.Is(err, upsd.ErrNoData)) || leaving() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
}
