package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"novastream/handlers"
	"novastream/services/accounts"
	"novastream/services/invitations"
	"novastream/services/sessions"
	"novastream/services/users"
)

import ()

func (app *serverApp) initAccounts() {

	// Initialize accounts before users — users table has a foreign key on accounts,
	// so the master account must exist before the default user can be created.

	if app.store != nil {
		app.accountsService, app.err = accounts.NewServiceWithStore(app.store)
	} else {
		app.accountsService, app.err = accounts.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise accounts: %v", app.err)
	}
	if initialPassword := app.accountsService.InitialMasterPassword(); initialPassword != "" {
		credentialPath := filepath.Join(app.settings.Cache.Directory, "initial_admin_password")
		if err := os.WriteFile(credentialPath, []byte(initialPassword+"\n"), 0o600); err != nil {
			log.Fatalf("failed to write initial admin credential: %v", err)
		}
		app.accountsService.SetBootstrapCredentialPath(credentialPath)
		fmt.Printf("🔐 Initial admin password written to %s (removed after password change)\n", credentialPath)
	}

	if app.store != nil {
		app.userService, app.err = users.NewServiceWithStore(app.store, app.settings.Cache.Directory)
	} else {
		app.userService, app.err = users.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise users: %v", app.err)
	}
	app.usersHandler = handlers.NewUsersHandler(app.userService, app.accountsService)

	if app.store != nil {
		app.sessionsService, app.err = sessions.NewServiceWithStore(app.store, 0)
	} else {
		app.sessionsService, app.err = sessions.NewService(app.settings.Cache.Directory, 0)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise sessions: %v", app.err)
	}

	if app.store != nil {
		app.invitationsService, app.err = invitations.NewServiceWithStore(app.store)
	} else {
		app.invitationsService, app.err = invitations.NewService(app.settings.Cache.Directory)
	}
	if app.err != nil {
		log.Fatalf("failed to initialise invitations: %v", app.err)
	}

}
