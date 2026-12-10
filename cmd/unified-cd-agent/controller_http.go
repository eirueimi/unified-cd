package main

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/eirueimi/unified-cd/internal/headercmd"
)

// controllerClients holds the HTTP clients the agent uses to reach the
// controller. Both send the configured headers and header-command values to the
// controller's host:port only; the transport adds nothing to any other host,
// so a presigned object-store URL (or a cloud metadata server, which uses its
// own client) never receives them.
type controllerClients struct {
	// API is for control-plane calls: enrollment, token refresh, claim, logs.
	// It has the standard 60s request timeout.
	API *http.Client
	// Objects is for artifact and cache transfers. Like objtransfer's default
	// client it bounds the wait for response headers but not the whole
	// request, which can legitimately last as long as a large transfer.
	Objects *http.Client
}

// newControllerClients builds the controller clients for server from the
// agent's headers and headerCommands settings. All clients share one set of
// header sources, so a command's cached value is fetched once for all of
// them. With nothing configured the transport is a pass-through.
func newControllerClients(server string, headers []string, commands []headercmd.Command, logger *slog.Logger) (*controllerClients, error) {
	static, err := headercmd.ParseStatic(headers)
	if err != nil {
		return nil, err
	}
	if err := headercmd.Validate(commands); err != nil {
		return nil, err
	}
	var sources []*headercmd.Source
	for _, c := range commands {
		sources = append(sources, headercmd.NewSource(c, headercmd.Options{Logger: logger}))
	}

	apiTransport := http.DefaultTransport.(*http.Transport).Clone()
	objTransport := http.DefaultTransport.(*http.Transport).Clone()
	objTransport.ResponseHeaderTimeout = 60 * time.Second
	return &controllerClients{
		API:     &http.Client{Timeout: 60 * time.Second, Transport: headercmd.NewTransport(apiTransport, server, static, sources)},
		Objects: &http.Client{Transport: headercmd.NewTransport(objTransport, server, static, sources)},
	}, nil
}
