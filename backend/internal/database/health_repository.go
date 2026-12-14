package database

import (
	"database/sql"
	"fmt"
)

// HealthRepository handles file health database operations
type HealthRepository struct {
	db interface {
		Exec(query string, args ...interface{}) (sql.Result, error)
		Query(query string, args ...interface{}) (*sql.Rows, error)
		QueryRow(query string, args ...interface{}) *sql.Row
	}
}

// NewHealthRepository creates a new health repository
func NewHealthRepository(db interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
	Query(query string, args ...interface{}) (*sql.Rows, error)
	QueryRow(query string, args ...interface{}) *sql.Row
}) *HealthRepository {
	return &HealthRepository{
		db: db,
	}
}

// UpdateFileHealth updates or inserts a file health record
func (r *HealthRepository) UpdateFileHealth(filePath string, status HealthStatus, errorMessage *string, sourceNzbPath *string, errorDetails *string) error {
	query := `
		INSERT INTO file_health (file_path, status, last_checked, last_error, source_nzb_path, error_details, retry_count, repair_retry_count, created_at, updated_at)
		VALUES (?, ?, datetime('now'), ?, ?, ?, 0, 0, datetime('now'), datetime('now'))
		ON CONFLICT(file_path) DO UPDATE SET
		status = excluded.status,
		last_checked = datetime('now'),
		last_error = excluded.last_error,
		source_nzb_path = COALESCE(excluded.source_nzb_path, source_nzb_path),
		error_details = excluded.error_details,
		updated_at = datetime('now')
		WHERE status != excluded.status OR last_error != excluded.last_error
	`

	_, err := r.db.Exec(query, filePath, status, errorMessage, sourceNzbPath, errorDetails)
	if err != nil {
		return fmt.Errorf("failed to update file health: %w", err)
	}

	return nil
}

// GetFileHealth retrieves health record for a specific file
func (r *HealthRepository) GetFileHealth(filePath string) (*FileHealth, error) {
	query := `
		SELECT id, file_path, status, last_checked, last_error, retry_count, max_retries,
		       repair_retry_count, max_repair_retries, next_retry_at, source_nzb_path, 
		       error_details, created_at, updated_at
		FROM file_health
		WHERE file_path = ?
	`

	var health FileHealth
	err := r.db.QueryRow(query, filePath).Scan(
		&health.ID, &health.FilePath, &health.Status, &health.LastChecked,
		&health.LastError, &health.RetryCount, &health.MaxRetries,
		&health.RepairRetryCount, &health.MaxRepairRetries,
		&health.NextRetryAt, &health.SourceNzbPath, &health.ErrorDetails,
		&health.CreatedAt, &health.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file health: %w", err)
	}

	return &health, nil
}

// GetFileHealthByID retrieves health record for a specific file by ID
func (r *HealthRepository) GetFileHealthByID(id int64) (*FileHealth, error) {
	query := `
		SELECT id, file_path, status, last_checked, last_error, retry_count, max_retries,
		       repair_retry_count, max_repair_retries, next_retry_at, source_nzb_path, 
		       error_details, created_at, updated_at
		FROM file_health
		WHERE id = ?
	`

	var health FileHealth
	err := r.db.QueryRow(query, id).Scan(
		&health.ID, &health.FilePath, &health.Status, &health.LastChecked,
		&health.LastError, &health.RetryCount, &health.MaxRetries,
		&health.RepairRetryCount, &health.MaxRepairRetries,
		&health.NextRetryAt, &health.SourceNzbPath, &health.ErrorDetails,
		&health.CreatedAt, &health.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get file health by ID: %w", err)
	}

	return &health, nil
}

// GetUnhealthyFiles returns files that need health checks (excluding repair_triggered files)
func (r *HealthRepository) GetUnhealthyFiles(limit int) ([]*FileHealth, error) {
	query := `
		SELECT id, file_path, status, last_checked, last_error, retry_count, max_retries,
		       repair_retry_count, max_repair_retries, next_retry_at, source_nzb_path, 
		       error_details, created_at, updated_at
		FROM file_health
		WHERE status IN ('pending', 'partial', 'corrupted') 
		  AND retry_count < max_retries
		  AND (next_retry_at IS NULL OR next_retry_at <= datetime('now'))
		ORDER BY 
		  CASE 
		    WHEN status = 'pending' THEN 0 
		    ELSE 1 
		  END,  -- Prioritize pending files
		  last_checked ASC
		LIMIT ?
	`

	rows, err := r.db.Query(query, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query unhealthy files: %w", err)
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
			return nil, fmt.Errorf("failed to scan file health: %w", err)
		}
		files = append(files, &health)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate unhealthy files: %w", err)
	}

	return files, nil
}

// GetFilesForRepairNotification returns files that need repair notification (repair_triggered status)
func (r *HealthRepository) GetFilesForRepairNotification(limit int) ([]*FileHealth, error) {
	query := `
		SELECT id, file_path, status, last_checked, last_error, retry_count, max_retries,
		       repair_retry_count, max_repair_retries, next_retry_at, source_nzb_path, 
		       error_details, created_at, updated_at
		FROM file_health
		WHERE status = 'repair_triggered'
		  AND repair_retry_count < max_repair_retries
		  AND (next_retry_at IS NULL OR next_retry_at <= datetime('now'))
		ORDER BY last_checked ASC
		LIMIT ?
	`

	rows, err := r.db.Query(query, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query files for repair notification: %w", err)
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
			return nil, fmt.Errorf("failed to scan file health for repair notification: %w", err)
		}
		files = append(files, &health)
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate files for repair notification: %w", err)
	}

	return files, nil
}

// IncrementRetryCount increments the retry count and calculates next retry time
func (r *HealthRepository) IncrementRetryCount(filePath string, errorMessage *string) error {
	// Exponential backoff: 1, 2, 4, 8, 16 minutes
	query := `
		UPDATE file_health 
		SET retry_count = retry_count + 1,
		    last_error = ?,
		    next_retry_at = datetime('now', '+' || (CASE 
		        WHEN retry_count = 0 THEN 1
		        WHEN retry_count = 1 THEN 2
		        WHEN retry_count = 2 THEN 4
		        WHEN retry_count = 3 THEN 8
		        ELSE 16
		    END) || ' minutes'),
			status = 'pending',
		    updated_at = datetime('now')
		WHERE file_path = ?
	`

	_, err := r.db.Exec(query, errorMessage, filePath)
	if err != nil {
		return fmt.Errorf("failed to increment retry count: %w", err)
	}

	return nil
}

// SetRepairTriggered sets a file's status to repair_triggered
func (r *HealthRepository) SetRepairTriggered(filePath string, errorMessage *string) error {
	query := `
		UPDATE file_health 
		SET status = 'repair_triggered',
		    last_error = ?,
		    next_retry_at = NULL,
		    updated_at = datetime('now')
		WHERE file_path = ?
	`

	result, err := r.db.Exec(query, errorMessage, filePath)
	if err != nil {
		return fmt.Errorf("failed to update file status to repair_triggered: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no file found to update status: %s", filePath)
	}

	return nil
}

// SetCorrupted sets a file's status to corrupted
func (r *HealthRepository) SetCorrupted(filePath string, errorMessage *string) error {
	query := `
		UPDATE file_health 
		SET status = 'corrupted',
		    last_error = ?,
		    next_retry_at = NULL,
		    updated_at = datetime('now')
		WHERE file_path = ?
	`

	result, err := r.db.Exec(query, errorMessage, filePath)
	if err != nil {
		return fmt.Errorf("failed to update file status to corrupted: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no file found to update status: %s", filePath)
	}

	return nil
}

// IncrementRepairRetryCount increments the repair retry count and calculates next retry time
func (r *HealthRepository) IncrementRepairRetryCount(filePath string, errorMessage *string) error {
	// Exponential backoff for repair retries: 5, 10, 20 minutes
	query := `
		UPDATE file_health 
		SET repair_retry_count = repair_retry_count + 1,
		    last_error = ?,
		    next_retry_at = datetime('now', '+' || (CASE 
		        WHEN repair_retry_count = 0 THEN 5
		        WHEN repair_retry_count = 1 THEN 10
		        WHEN repair_retry_count = 2 THEN 20
		        ELSE 30
		    END) || ' minutes'),
		    status = 'repair_triggered',
		    updated_at = datetime('now')
		WHERE file_path = ?
	`

	_, err := r.db.Exec(query, errorMessage, filePath)
	if err != nil {
		return fmt.Errorf("failed to increment repair retry count: %w", err)
	}

	return nil
}

// MarkAsCorrupted permanently marks a file as corrupted after all retries are exhausted
func (r *HealthRepository) MarkAsCorrupted(filePath string, finalError *string) error {
	query := `
		UPDATE file_health 
		SET status = 'corrupted',
		    last_error = ?,
		    next_retry_at = NULL,
		    updated_at = datetime('now')
		WHERE file_path = ?
	`

	result, err := r.db.Exec(query, finalError, filePath)
	if err != nil {
		return fmt.Errorf("failed to mark file as corrupted: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no file found to mark as corrupted: %s", filePath)
	}

	return nil
}

// GetHealthStats returns statistics about file health
func (r *HealthRepository) GetHealthStats() (map[HealthStatus]int, error) {
	query := `
		SELECT status, COUNT(*) 
		FROM file_health 
		GROUP BY status
	`

	rows, err := r.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("failed to get health stats: %w", err)
	}
	defer rows.Close()

	stats := make(map[HealthStatus]int)
	for rows.Next() {
		var status HealthStatus
		var count int
		err := rows.Scan(&status, &count)
		if err != nil {
			return nil, fmt.Errorf("failed to scan health stats: %w", err)
		}
		stats[status] = count
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to iterate health stats: %w", err)
	}

	return stats, nil
}

// SetRepairTriggeredByID sets a file's status to repair_triggered by ID
func (r *HealthRepository) SetRepairTriggeredByID(id int64, errorMessage *string) error {
	query := `
		UPDATE file_health 
		SET status = 'repair_triggered',
		    last_error = ?,
		    next_retry_at = NULL,
		    updated_at = datetime('now')
		WHERE id = ?
	`

	result, err := r.db.Exec(query, errorMessage, id)
	if err != nil {
		return fmt.Errorf("failed to update file status to repair_triggered by ID: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no file found to update status with ID: %d", id)
	}

	return nil
}

// SetFileCheckingByID sets a file's status to 'checking' by ID
func (r *HealthRepository) SetFileCheckingByID(id int64) error {
	query := `
		UPDATE file_health 
		SET status = ?,
		    updated_at = datetime('now')
		WHERE id = ?
	`

	_, err := r.db.Exec(query, HealthStatusChecking, id)
	if err != nil {
		return fmt.Errorf("failed to set file status to checking by ID: %w", err)
	}

	return nil
}

// DeleteHealthRecordByID removes a specific health record from the database by ID
func (r *HealthRepository) DeleteHealthRecordByID(id int64) error {
	query := `DELETE FROM file_health WHERE id = ?`

	result, err := r.db.Exec(query, id)
	if err != nil {
		return fmt.Errorf("failed to delete health record by ID: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no health record found to delete with ID: %d", id)
	}

	return nil
}

// DeleteHealthRecord removes a specific health record from the database
func (r *HealthRepository) DeleteHealthRecord(filePath string) error {
	query := `DELETE FROM file_health WHERE file_path = ?`

	result, err := r.db.Exec(query, filePath)
	if err != nil {
		return fmt.Errorf("failed to delete health record: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("no health record found to delete: %s", filePath)
	}

	return nil
}
