package main

import (
	"errors"
	"net/http"
)

// readyzHandler answers 200 while upsd serves the NUT protocol for the UPS,
// the image's product, and 503 while it does not answer it or once the
// container stops: from PID 1's drain file or SIGTERM closing stopping, each
// checked before the probe and again before a 200. An ERR reply such as DATA-STALE is
// ready: upsd serves its clients, and the UPS link behind it is /healthz's
// verdict, never readiness's. The exporter serves only once it has written its
// ready file and dropped root, so nothing else is waited on.
func readyzHandler(upsd upsdClient, state wrapperState, stopping <-chan struct{}) http.Handler {
	leaving := func() bool {
		select {
		case <-stopping:
			return true
		default:
			return state.draining()
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if leaving() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		err := upsd.probeStatus(r.Context())
		if (err != nil && !errors.Is(err, errUPSData)) || leaving() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
}
