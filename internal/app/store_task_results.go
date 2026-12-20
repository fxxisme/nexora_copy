package app

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

const taskResultSchema = `CREATE TABLE IF NOT EXISTS app_image_task_results(
 owner_id TEXT NOT NULL,task_id TEXT NOT NULL,position BIGINT NOT NULL,payload TEXT NOT NULL,
 PRIMARY KEY(owner_id,task_id,position),
 FOREIGN KEY(owner_id,task_id) REFERENCES app_image_tasks(owner_id,id) ON DELETE CASCADE)`

func (s *Store) migrateTaskResults(tx *sql.Tx) error {
	// Process bounded batches. Each successful batch clears the old inline value
	// in this same migration transaction, so a restart never duplicates results.
	for {
		rows, err := tx.Query(`SELECT owner_id,id,data FROM app_image_tasks WHERE data NOT IN ('null','','[]') ORDER BY owner_id,id LIMIT 100`)
		if err != nil {
			return err
		}
		var tasks []ImageTask
		for rows.Next() {
			var t ImageTask
			var raw string
			if err = rows.Scan(&t.OwnerID, &t.ID, &raw); err != nil {
				rows.Close()
				return err
			}
			if err = json.Unmarshal([]byte(raw), &t.Data); err != nil {
				rows.Close()
				return fmt.Errorf("invalid results for task %q: %w", t.ID, err)
			}
			tasks = append(tasks, t)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(tasks) == 0 {
			break
		}
		for _, t := range tasks {
			if err = s.replaceTaskResults(tx, t); err != nil {
				return err
			}
			if _, err = tx.Exec("UPDATE app_image_tasks SET data='null' WHERE owner_id="+s.bind(1)+" AND id="+s.bind(2), t.OwnerID, t.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) replaceTaskResults(tx *sql.Tx, t ImageTask) error {
	if _, err := tx.Exec("DELETE FROM app_image_task_results WHERE owner_id="+s.bind(1)+" AND task_id="+s.bind(2)+" AND position>="+s.bind(3), t.OwnerID, t.ID, len(t.Data)); err != nil {
		return err
	}
	for pos, item := range t.Data {
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO app_image_task_results(owner_id,task_id,position,payload) VALUES ("+s.placeholders(4, 1)+") ON CONFLICT(owner_id,task_id,position) DO UPDATE SET payload=excluded.payload WHERE app_image_task_results.payload<>excluded.payload", t.OwnerID, t.ID, pos, string(raw))
		if err != nil {
			return err
		}
	}
	return nil
}

// A single statement provides a consistent snapshot of the parent and the
// ordered result rows without a per-task query or a second database connection.
func (s *Store) taskReadColumns() string {
	aggregate := "group_concat(payload, ',' ORDER BY position)"
	if s.backend == "postgres" {
		aggregate = "string_agg(payload, ',' ORDER BY position)"
	}
	expression := "COALESCE((SELECT '[' || " + aggregate + " || ']' FROM app_image_task_results r WHERE r.owner_id=app_image_tasks.owner_id AND r.task_id=app_image_tasks.id),data) AS data"
	fields := strings.Split(taskCodec.columns(), ",")
	for i, f := range fields {
		if f == "data" {
			fields[i] = expression
		}
	}
	return strings.Join(fields, ",")
}

func taskRowValues(t ImageTask) ([]any, error) {
	if len(t.Data) > 0 {
		t.Data = nil
	}
	return taskCodec.values(t)
}
