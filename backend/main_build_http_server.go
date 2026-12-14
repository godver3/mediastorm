package main

import (
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"time"

	"novastream/utils"
)

import ()

func (app *serverApp) buildHTTPServer() {
	if app.settings.Server.BasePath != "" {
		app.handler = utils.BasePathHandler(app.settings.Server.BasePath, app.r)
		fmt.Printf("📁 Base path prefix: %s (requests to %s/* will be routed normally)\n", app.settings.Server.BasePath, app.settings.Server.BasePath)
	}

	// Create HTTP server with timeouts
	app.srv = &http.Server{
		Addr:              app.addr,
		Handler:           app.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      0, // No write timeout for streaming
		IdleTimeout:       120 * time.Second,
	}

	// Setup graceful shutdown
	app.shutdownChan = make(chan os.Signal, 1)
	signal.Notify(app.shutdownChan, shutdownSignals()...)
}
