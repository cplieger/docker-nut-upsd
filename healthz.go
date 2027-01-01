package main

import (
	"context"
	"net/http"

	"github.com/cplieger/docker-nut-upsd/internal/upsd"
	"github.com/cplieger/go/health/v2"
)

const upsStatusStaleReason = "upsd has no fresh status for the UPS: the data is stale, the driver is not connected, or upsd did not answer."

// upsStatusFresh is the question the image's HEALTHCHECK asks upsd through
// `nut-upsd health`, ups.status under a 3-second limit,
// so /healthz and Docker health give one verdict. Change both together.
type upsStatusFresh struct {
	upsd upsd.Client
}

// Healthy reports whether upsd answered with the UPS's ups.status.
func (s upsStatusFresh) Healthy() bool { return s.upsd.Status(context.Background()) == nil }

func healthzHandler(server upsd.Client) http.Handler {
	return health.CheckHandler(health.Check{Signal: upsStatusFresh{upsd: server}, Reason: upsStatusStaleReason})
}
