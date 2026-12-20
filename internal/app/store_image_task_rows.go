package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

var taskCodec = newStructSQLCodec[ImageTask]()

func (s *Store) migrateImageTaskRows() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO app_collection_locks (name,version) VALUES ('image_tasks',0) ON CONFLICT (name) DO NOTHING"); err != nil {
		return err
	}
	if err := lockCollectionRows(s, tx, "image_tasks"); err != nil {
		return err
	}
	definitions := append([]string{"ordinal BIGINT NOT NULL DEFAULT 0"}, taskCodec.definitions()...)
	definitions = append(definitions, "PRIMARY KEY (owner_id,id)")
	for _, stmt := range []string{
		"CREATE TABLE IF NOT EXISTS app_image_tasks (" + strings.Join(definitions, ",") + ")",
		taskResultSchema,
		"CREATE INDEX IF NOT EXISTS app_image_task_ordinal_idx ON app_image_tasks(ordinal,owner_id,id)",
		"CREATE INDEX IF NOT EXISTS app_image_task_owner_status_idx ON app_image_tasks (owner_id,status)",
		"CREATE INDEX IF NOT EXISTS app_image_task_active_idx ON app_image_tasks (ordinal,owner_id,id) WHERE status IN ('running','queued','pending')",
		"CREATE TABLE IF NOT EXISTS app_image_task_owners (owner_id TEXT PRIMARY KEY, version BIGINT NOT NULL DEFAULT 0)",
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	var marker string
	err = tx.QueryRow("SELECT name FROM app_migrations WHERE name='image_task_rows_v2'").Scan(&marker)
	if err == nil {
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var payload string
	err = tx.QueryRow("SELECT payload FROM app_documents WHERE name='image_tasks.json'").Scan(&payload)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		var tasks []ImageTask
		if err := json.Unmarshal([]byte(payload), &tasks); err != nil {
			return fmt.Errorf("decode legacy image tasks: %w", err)
		}
		for i, t := range tasks {
			if err := s.insertImageTaskTx(tx, t, int64(i)); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec("INSERT INTO app_migrations (name) VALUES ('image_task_rows_v2')"); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) readImageTaskRows(q rowQueryer, suffix string, args ...any) ([]ImageTask, error) {
	defer s.monitorDB("tasks.query", time.Now())
	rows, err := q.Query("SELECT "+s.taskReadColumns()+" FROM app_image_tasks "+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tasks := []ImageTask{}
	for rows.Next() {
		task, err := taskCodec.scan(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}
func (s *Store) imageTask(owner, id string) (ImageTask, bool, error) {
	rows, err := s.readImageTaskRows(s.db, "WHERE owner_id="+s.bind(1)+" AND id="+s.bind(2), owner, id)
	if err != nil {
		return ImageTask{}, false, err
	}
	if len(rows) == 0 {
		return ImageTask{}, false, nil
	}
	return rows[0], true, nil
}
func (s *Store) loadImageTaskRowsTx(tx *sql.Tx, owner, id string) ([]ImageTask, error) {
	query := "WHERE owner_id=" + s.bind(1) + " AND id=" + s.bind(2)
	if s.backend == "postgres" {
		query += " FOR UPDATE"
	}
	return s.readImageTaskRows(tx, query, owner, id)
}
func (s *Store) insertImageTaskTx(tx *sql.Tx, task ImageTask, ordinal int64) error {
	values, err := taskRowValues(task)
	if err != nil {
		return err
	}
	values = append([]any{ordinal}, values...)
	_, err = tx.Exec("INSERT INTO app_image_tasks (ordinal,"+taskCodec.columns()+") VALUES ("+s.placeholders(len(values), 1)+")", values...)
	if err != nil || len(task.Data) == 0 {
		return err
	}
	return s.replaceTaskResults(tx, task)
}
func (s *Store) saveImageTaskTx(tx *sql.Tx, task ImageTask) error {
	values, err := taskRowValues(task)
	if err != nil {
		return err
	}
	sets := []string{}
	for i, f := range taskCodec.fields {
		sets = append(sets, f.name+"="+s.bind(i+1))
	}
	values = append(values, task.OwnerID, task.ID)
	_, err = tx.Exec("UPDATE app_image_tasks SET "+strings.Join(sets, ",")+" WHERE owner_id="+s.bind(len(values)-1)+" AND id="+s.bind(len(values)), values...)
	if err != nil {
		return err
	}
	return s.replaceTaskResults(tx, task)
}
func (s *Store) updateImageTask(owner, id string, mutate func(*ImageTask) bool) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	tasks, err := s.loadImageTaskRowsTx(tx, owner, id)
	if err != nil {
		return false, err
	}
	if len(tasks) == 0 || !mutate(&tasks[0]) {
		return false, nil
	}
	if err := s.saveImageTaskTx(tx, tasks[0]); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
func (s *Store) replaceImageTaskRows(mutate func([]ImageTask) []ImageTask) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockCollectionRows(s, tx, "image_tasks"); err != nil {
		return err
	}
	query := "ORDER BY ordinal,owner_id,id"
	if s.backend == "postgres" {
		query += " FOR UPDATE"
	}
	tasks, err := s.readImageTaskRows(tx, query)
	if err != nil {
		return err
	}
	before := map[imageTaskKey]ImageTask{}
	for _, t := range tasks {
		copy, err := cloneSQLRecord(t)
		if err != nil {
			return err
		}
		before[imageTaskKey{t.OwnerID, t.ID}] = copy
	}
	next := mutate(tasks)
	seen := map[imageTaskKey]bool{}
	for i, t := range next {
		key := imageTaskKey{t.OwnerID, t.ID}
		if seen[key] {
			return errors.New("duplicate image task owner/id")
		}
		seen[key] = true
		if old, ok := before[key]; ok {
			if !reflect.DeepEqual(old, t) {
				if err := s.saveImageTaskTx(tx, t); err != nil {
					return err
				}
			}
			if _, err := tx.Exec("UPDATE app_image_tasks SET ordinal="+s.bind(1)+" WHERE owner_id="+s.bind(2)+" AND id="+s.bind(3)+" AND ordinal<>"+s.bind(4), i, t.OwnerID, t.ID, i); err != nil {
				return err
			}
		} else {
			if err := s.insertImageTaskTx(tx, t, int64(i)); err != nil {
				return err
			}
		}
	}
	for key := range before {
		if !seen[key] {
			if _, err := tx.Exec("DELETE FROM app_image_tasks WHERE owner_id="+s.bind(1)+" AND id="+s.bind(2), key.ownerID, key.id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
func (s *Store) insertImageTask(task ImageTask) (ImageTask, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return ImageTask{}, false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO app_image_task_owners (owner_id,version) VALUES ("+s.bind(1)+",0) ON CONFLICT (owner_id) DO NOTHING", task.OwnerID); err != nil {
		return ImageTask{}, false, err
	}
	query := "SELECT version FROM app_image_task_owners WHERE owner_id=" + s.bind(1)
	if s.backend == "postgres" {
		query += " FOR UPDATE"
	}
	var version int
	if err := tx.QueryRow(query, task.OwnerID).Scan(&version); err != nil {
		return ImageTask{}, false, err
	}
	existing, err := s.loadImageTaskRowsTx(tx, task.OwnerID, task.ID)
	if err != nil {
		return ImageTask{}, false, err
	}
	if len(existing) > 0 {
		return existing[0], false, tx.Commit()
	}

	var ordinal int64
	if err := tx.QueryRow("SELECT COALESCE(MIN(ordinal),0)-1 FROM app_image_tasks").Scan(&ordinal); err != nil {
		return ImageTask{}, false, err
	}
	if err := s.insertImageTaskTx(tx, task, ordinal); err != nil {
		return ImageTask{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return ImageTask{}, false, err
	}
	return task, true, nil
}
