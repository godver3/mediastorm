package handlers

import (
	"net/http"
	"strings"

	"github.com/gorilla/mux"
)

// requireRouteUser reads the {userID} route variable and checks the user
// exists, writing the error response itself when it cannot return one.
func requireRouteUser(w http.ResponseWriter, r *http.Request, users userService) (string, bool) {
	userID := strings.TrimSpace(mux.Vars(r)["userID"])
	if userID == "" {
		http.Error(w, "user id is required", http.StatusBadRequest)
		return "", false
	}
	if users != nil && !users.Exists(userID) {
		http.Error(w, "user not found", http.StatusNotFound)
		return "", false
	}
	return userID, true
}
