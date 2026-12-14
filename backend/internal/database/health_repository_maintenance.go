package database

import (
	"fmt"
	"strings"
	"time"
)

// CleanupHealthRecords removes health records for files that no longer exist
func (r *HealthRepository) CleanupHealthRecords(existingFiles []string) error {
	if len(existingFiles) == 0 {
		// Remove all records if no files exist
		_, err := r.db.Exec("DELETE FROM file_health")
		return err
	}

	// Create placeholders for IN clause
	placeholders := make([]string, len(existingFiles))
	args := make([]interface{}, len(existingFiles))
	for i, file := range existingFiles {
		placeholders[i] = "?"
		args[i] = file
	}

	placeholderStr := "?" + strings.Repeat(",?", len(existingFiles)-1)
	query := fmt.Sprintf(`
		DELETE FROM file_health 
		WHERE file_path NOT IN (%s)
	`, placeholderStr)

	_, err := r.db.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("failed to cleanup health records: %w", err)
	}

	return nil
}

// AddFileToHealthCheck adds a file to the health database for checking
func (r *HealthRepository) AddFileToHealthCheck(filePath string, maxRetries int, sourceNzbPath *string) error {
	query := `
		INSERT INTO file_health (file_path, status, last_checked, retry_count, max_retries, repair_retry_count, max_repair_retries, source_nzb_path, created_at, updated_at)
		VALUES (?, ?, datetime('now'), 0, ?, 0, 3, ?, datetime('now'), datetime('now'))
		ON CONFLICT(file_path) DO UPDATE SET
		max_retries = excluded.max_retries,
		max_repair_retries = excluded.max_repair_retries,
		source_nzb_path = COALESCE(excluded.source_nzb_path, source_nzb_path),
		updated_at = datetime('now')
	`

	_, err := r.db.Exec(query, filePath, HealthStatusPending, maxRetries, sourceNzbPath)
	if err != nil {
		return fmt.Errorf("failed to add file to health check: %w", err)
	}

	return nil
}

// ListHealthItems returns all health records with optional filtering, sorting and pagination
func (r *HealthRepository) ListHealthItems(statusFilter *HealthStatus, limit, offset int, sinceFilter *time.Time, search string, sortBy string, sortOrder string) ([]*FileHealth, error) {
	// Validate and prepare ORDER BY clause
	orderClause := "created_at DESC"
	if sortBy != "" {
		// Whitelist of allowed sort fields to prevent SQL injection
		allowedFields := map[string]string{
			"file_path":  "file_path",
			"created_at": "created_at",
			"status":     "status",
		}

		if field, ok := allowedFields[sortBy]; ok {
			orderDirection := "ASC"
			if sortOrder == "desc" || sortOrder == "DESC" {
				orderDirection = "DESC"
			}
			orderClause = fmt.Sprintf("%s %s", field, orderDirection)
		}
	}

	query := fmt.Sprintf(`
		SELECT id, file_path, status, last_checked, last_error, retry_count, max_retries,
		       repair_retry_count, max_repair_retries, next_retry_at, source_nzb_path,
		       error_details, created_at, updated_at
		FROM file_health
		WHERE (? IS NULL OR status = ?)
		  AND (? IS NULL OR created_at >= ?)
		  AND (? = '' OR file_path LIKE ? OR (source_nzb_path IS NOT NULL AND source_nzb_path LIKE ?))
		ORDER BY %s
		LIMIT ? OFFSET ?
	`, orderClause)

	// Prepare arguments for the query
	var statusParam interface{} = nil
	if statusFilter != nil {
		statusParam = string(*statusFilter)
	}

	var sinceParam interface{} = nil
	if sinceFilter != nil {
		sinceParam = sinceFilter.Format("2006-01-02 15:04:05")
	}

	// Prepare search parameter with wildcards
	searchPattern := "%" + search + "%"

	args := []interface{}{
		statusParam, statusParam, // status filter (checked twice in WHERE clause)
		sinceParam, sinceParam, // since filter (checked twice in WHERE clause)
		search, searchPattern, searchPattern, // search filter (file_path and source_nzb_path)
		limit, offset,
	}

	rows, err := r.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query health items: %w", err)
	}
	defer rows.Close()

	var files []*FileHealth
	for rows.Next() {
		var health FileHealth
		err := rows.Scan(
			&health.ID, &health.FilePath, &health.Status, &health.LastChecked,
			&health.LastError, &health.RetryCount, &health.MaxRetries,
			&health.RepairRetryCount, &health.MaxRepairRetries,
			&health.NextRetryAt, &health.SourceNzbPath, &health.ErrorDetails,
			&health.CreatedAt, &health.UpdatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan health item: %w", err)
		}
		files = append(files, &health)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate health items: %w", err)
	}

	return files, nil
}

// CountHealthItems returns the total count of health records with optional filtering
func (r *HealthRepository) CountHealthItems(statusFilter *HealthStatus, sinceFilter *time.Time, search string) (int, error) {
	query := `
		SELECT COUNT(*) 
		FROM file_health
		WHERE (? IS NULL OR status = ?)
		  AND (? IS NULL OR created_at >= ?)
		  AND (? = '' OR file_path LIKE ? OR (source_nzb_path IS NOT NULL AND source_nzb_path LIKE ?))
	`

	// Prepare arguments for the query
	var statusParam interface{} = nil
	if statusFilter != nil {
		statusParam = string(*statusFilter)
	}

	var sinceParam interface{} = nil
	if sinceFilter != nil {
		sinceParam = sinceFilter.Format("2006-01-02 15:04:05")
	}

	// Prepare search parameter with wildcards
	searchPattern := "%" + search + "%"

	args := []interface{}{
		statusParam, statusParam, // status filter (checked twice in WHERE clause)
		sinceParam, sinceParam, // since filter (checked twice in WHERE clause)
		search, searchPattern, searchPattern, // search filter (file_path and source_nzb_path)
	}

	var count int
	err := r.db.QueryRow(query, args...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count health items: %w", err)
	}

	return count, nil
}

// SetFileChecking sets a file's status to 'checking'
func (r *HealthRepository) SetFileChecking(filePath string) error {
	query := `
		UPDATE file_health 
		SET status = ?,
		    updated_at = datetime('now')
		WHERE file_path = ?
	`

	_, err := r.db.Exec(query, HealthStatusChecking, filePath)
	if err != nil {
		return fmt.Errorf("failed to set file status to checking: %w", err)
	}

	return nil
}

func (r *HealthRepository) ResetFileAllChecking() error {
	query := `
		UPDATE file_health
		SET status = ?,
		    updated_at = datetime('now')
		WHERE status = ?
	`

	_, err := r.db.Exec(query, HealthStatusPending, HealthStatusChecking)
	if err != nil {
		return fmt.Errorf("failed to reset all file statuses: %w", err)
	}

	return nil
}

// DeleteHealthRecordsBulk removes multiple health records from the database
func (r *HealthRepository) DeleteHealthRecordsBulk(filePaths []string) error {
	if len(filePaths) == 0 {
		return nil
	}

	// Build placeholders for the IN clause
	placeholders := make([]string, len(filePaths))
	args := make([]interface{}, len(filePaths))
	for i, path := range filePaths {
		placeholders[i] = "?"
		args[i] = path
	}

	query := fmt.Sprintf(`DELETE FROM file_health WHERE file_path IN (%s)`, strings.Join(placeholders, ","))

	result, err := r.db.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("failed to delete health records: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no health records found to delete")
	}

	return nil
}

// ResetHealthChecksBulk resets multiple health records to pending status
func (r *HealthRepository) ResetHealthChecksBulk(filePaths []string) (int, error) {
	if len(filePaths) == 0 {
		return 0, nil
	}

	// Build placeholders for the IN clause
	placeholders := make([]string, len(filePaths))
	args := make([]interface{}, len(filePaths))
	for i, path := range filePaths {
		placeholders[i] = "?"
		args[i] = path
	}

	query := fmt.Sprintf(`
		UPDATE file_health
		SET status = '%s',
		    retry_count = 0,
		    repair_retry_count = 0,
		    next_retry_at = NULL,
		    last_error = NULL,
		    error_details = NULL,
		    updated_at = datetime('now')
		WHERE file_path IN (%s)
	`, HealthStatusPending, strings.Join(placeholders, ","))

	result, err := r.db.Exec(query, args...)
	if err != nil {
		return 0, fmt.Errorf("failed to reset health records: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get rows affected: %w", err)
	}

	return int(rowsAffected), nil
}
