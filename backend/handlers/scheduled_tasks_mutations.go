package handlers

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"novastream/config"
)

// CreateTask adds a new scheduled task
// POST /admin/api/scheduled-tasks
func (h *ScheduledTasksHandler) CreateTask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type      config.ScheduledTaskType      `json:"type"`
		Name      string                        `json:"name"`
		Frequency config.ScheduledTaskFrequency `json:"frequency"`
		Config    map[string]string             `json:"config"`
		Enabled   bool                          `json:"enabled"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	// Validate task type
	if req.Type == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Task type is required",
		})
		return
	}

	// Validate task name
	if req.Name == "" {
		req.Name = string(req.Type)
	}

	// Validate frequency
	if req.Frequency == "" {
		req.Frequency = config.ScheduledTaskFrequency12Hours
	}
	if err := validateScheduledTaskFrequency(req.Type, req.Frequency); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	if req.Type == config.ScheduledTaskTypePrewarm && req.Config == nil {
		req.Config = map[string]string{}
	}
	if err := validateScheduledTaskConfig(req.Type, req.Config, h.usersService); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	task := config.ScheduledTask{
		ID:         uuid.New().String(),
		Type:       req.Type,
		Name:       req.Name,
		Frequency:  req.Frequency,
		Config:     req.Config,
		Enabled:    req.Enabled,
		LastStatus: config.ScheduledTaskStatusPending,
		CreatedAt:  time.Now().UTC(),
	}
	if !h.canAccessTask(r, task) {
		http.Error(w, "automation must belong to one of your profiles", http.StatusForbidden)
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		settings.ScheduledTasks.Tasks = append(settings.ScheduledTasks.Tasks, task)

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	// Auto-trigger "once" tasks immediately
	if task.Frequency == config.ScheduledTaskFrequencyOnce && task.Enabled {
		if err := h.schedulerService.RunTaskNow(task.ID); err != nil {
			log.Printf("[scheduler] Failed to auto-trigger one-time task %s: %v", task.ID, err)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"task":    task,
	})
}

// UpdateTask modifies an existing task
// PUT /admin/api/scheduled-tasks/{taskID}
func (h *ScheduledTasksHandler) UpdateTask(w http.ResponseWriter, r *http.Request) {
	taskID := mux.Vars(r)["taskID"]
	if taskID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Task ID is required",
		})
		return
	}

	var req struct {
		Name      string                        `json:"name"`
		Frequency config.ScheduledTaskFrequency `json:"frequency"`
		Config    map[string]string             `json:"config"`
		Enabled   *bool                         `json:"enabled"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	var updatedTask *config.ScheduledTask
	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {
		for i := range settings.ScheduledTasks.Tasks {
			if settings.ScheduledTasks.Tasks[i].ID == taskID {
				if !h.canAccessTask(r, settings.ScheduledTasks.Tasks[i]) {
					writeTaskNotFound(w)
					return errSettingsUpdateAborted
				}
				if req.Name != "" {
					settings.ScheduledTasks.Tasks[i].Name = req.Name
				}
				if req.Frequency != "" {
					settings.ScheduledTasks.Tasks[i].Frequency = req.Frequency
				}
				if req.Config != nil {
					settings.ScheduledTasks.Tasks[i].Config = req.Config
				}
				if req.Enabled != nil {
					settings.ScheduledTasks.Tasks[i].Enabled = *req.Enabled
				}
				updatedTask = &settings.ScheduledTasks.Tasks[i]
				break
			}
		}

		if updatedTask == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error": "Task not found",
			})
			return errSettingsUpdateAborted
		}

		if updatedTask.Type == config.ScheduledTaskTypePrewarm && updatedTask.Config == nil {
			updatedTask.Config = map[string]string{}
		}
		if err := validateScheduledTaskFrequency(updatedTask.Type, updatedTask.Frequency); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error": err.Error(),
			})
			return errSettingsUpdateAborted
		}

		if err := validateScheduledTaskConfig(updatedTask.Type, updatedTask.Config, h.usersService); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error": err.Error(),
			})
			return errSettingsUpdateAborted
		}
		if !h.canAccessTask(r, *updatedTask) {
			http.Error(w, "automation must belong to one of your profiles", http.StatusForbidden)
			return errSettingsUpdateAborted
		}

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"task":    updatedTask,
	})
}

// DeleteTask removes a scheduled task
// DELETE /admin/api/scheduled-tasks/{taskID}
func (h *ScheduledTasksHandler) DeleteTask(w http.ResponseWriter, r *http.Request) {
	taskID := mux.Vars(r)["taskID"]
	if taskID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Task ID is required",
		})
		return
	}
	if _, ok := h.findAccessibleTask(r, taskID); !ok {
		writeTaskNotFound(w)
		return
	}

	// Check if task is currently running
	if h.schedulerService.IsTaskRunning(taskID) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Cannot delete a running task",
		})
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		found := false
		for i := range settings.ScheduledTasks.Tasks {
			if settings.ScheduledTasks.Tasks[i].ID == taskID {
				settings.ScheduledTasks.Tasks = append(
					settings.ScheduledTasks.Tasks[:i],
					settings.ScheduledTasks.Tasks[i+1:]...,
				)
				found = true
				break
			}
		}

		if !found {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error": "Task not found",
			})
			return errSettingsUpdateAborted
		}

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
	})
}

// RunTaskNow triggers immediate execution of a task
// POST /admin/api/scheduled-tasks/{taskID}/run
func (h *ScheduledTasksHandler) RunTaskNow(w http.ResponseWriter, r *http.Request) {
	taskID := mux.Vars(r)["taskID"]
	if taskID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Task ID is required",
		})
		return
	}
	if _, ok := h.findAccessibleTask(r, taskID); !ok {
		writeTaskNotFound(w)
		return
	}

	fullSync := false
	if value := r.URL.Query().Get("fullSync"); value != "" {
		var err error
		fullSync, err = strconv.ParseBool(value)
		if err != nil {
			writeJSONError(w, "fullSync must be a boolean", http.StatusBadRequest)
			return
		}
	}

	if err := h.schedulerService.RunTaskNow(taskID, fullSync); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Task execution started",
	})
}

// ToggleTask enables or disables a task
// POST /admin/api/scheduled-tasks/{taskID}/toggle
func (h *ScheduledTasksHandler) ToggleTask(w http.ResponseWriter, r *http.Request) {
	taskID := mux.Vars(r)["taskID"]
	if taskID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Task ID is required",
		})
		return
	}
	if _, ok := h.findAccessibleTask(r, taskID); !ok {
		writeTaskNotFound(w)
		return
	}

	var req struct {
		Enabled bool `json:"enabled"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Invalid request body: " + err.Error(),
		})
		return
	}

	if !updateSettingsOr(h.configManager, func(settings *config.Settings) error {

		var updatedTask *config.ScheduledTask
		for i := range settings.ScheduledTasks.Tasks {
			if settings.ScheduledTasks.Tasks[i].ID == taskID {
				settings.ScheduledTasks.Tasks[i].Enabled = req.Enabled
				updatedTask = &settings.ScheduledTasks.Tasks[i]
				break
			}
		}

		if updatedTask == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error": "Task not found",
			})
			return errSettingsUpdateAborted
		}

		return nil
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to load settings: " + err.Error(),
		})
	}, func(err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "Failed to save settings: " + err.Error(),
		})
	}) {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"enabled": req.Enabled,
	})
}
