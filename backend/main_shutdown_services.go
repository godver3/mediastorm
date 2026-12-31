package main

import (
	"context"
	"log"
	"time"

	"novastream/models"
)

func (app *serverApp) shutdownServices() {
	shutdownNotificationCtx, shutdownNotificationCancel := context.WithTimeout(app.shutdownCtx, 10*time.Second)
	if err := app.notificationService.NotifySystem(shutdownNotificationCtx, models.NotificationEventSystemShutdown); err != nil {
		log.Printf("[notifications] shutdown delivery failed: %v", err)
	}
	shutdownNotificationCancel()

	// Stop background cache manager
	app.metadataService.StopBackgroundCacheManager()
	app.metadataService.StopBackgroundTopTenWorker()
	app.prewarmService.Stop()

	// Stop scheduler service
	log.Println("🧹 Stopping scheduler service...")
	if err := app.schedulerService.Stop(app.shutdownCtx); err != nil {
		log.Printf("Scheduler shutdown error: %v", err)
	}
	if app.recordingsService != nil {
		log.Println("🧹 Stopping recordings service...")
		if err := app.recordingsService.Stop(app.shutdownCtx); err != nil {
			log.Printf("Recordings shutdown error: %v", err)
		}
	}

	// Stop calendar service background refresh
	app.calendarService.Stop()

	// Stop NZB system workers first to cancel background processing
	log.Println("🧹 Stopping NZB system workers...")
	if err := app.nzbSystem.StopService(app.shutdownCtx); err != nil {
		log.Printf("NZB system shutdown error: %v", err)
	}

	app.plexBridge.Shutdown(app.shutdownCtx)
	if app.jellyfinBridge.Status().Running {
		log.Println("🧹 Stopping Jellyfin bridge...")
	}
	app.jellyfinBridge.Shutdown(app.shutdownCtx)

	// Cleanup video handler (includes HLS manager shutdown)
	if app.videoHandler != nil {
		log.Println("🧹 Cleaning up video handler...")
		app.videoHandler.Shutdown()
	}

	// Shutdown HTTP server gracefully
	if err := app.srv.Shutdown(app.shutdownCtx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}

	log.Println("✅ Shutdown complete")
}
