package app

import (
	"strings"
	"time"
)

// Cancellation settles the persisted charge in the same transaction as the
// terminal state. The running goroutine may finish later, but cannot charge or
// refund the same task a second time.
func (s *Store) cancelImageTasks(identity Identity, ids []string) ([]string, []imageTaskKey, []string, []string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	defer tx.Rollback()
	if len(ids) == 0 {
		return []string{}, nil, []string{}, []string{}, nil
	}
	args := []any{}
	for _, id := range ids {
		args = append(args, id)
	}
	where := "WHERE id IN (" + s.placeholders(len(ids), 1) + ")"
	if identity.Role != "admin" {
		args = append(args, identity.ID)
		where += " AND owner_id=" + s.bind(len(args))
	}
	where += " ORDER BY owner_id,id"
	if s.backend == "postgres" {
		where += " FOR UPDATE"
	}
	tasks, err := s.readImageTaskRows(tx, where, args...)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	canceled, skipped, missing := []string{}, []string{}, []string{}
	keys := []imageTaskKey{}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		index, matches := -1, 0
		for i, t := range tasks {
			if t.ID == id {
				matches++
				if t.OwnerID == identity.ID || index < 0 {
					index = i
				}
			}
		}
		if index < 0 {
			missing = append(missing, id)
			continue
		}
		task := &tasks[index]
		if (task.OwnerID != identity.ID && matches > 1) || !isActiveImageTaskStatus(task.Status) {
			skipped = append(skipped, id)
			continue
		}
		if !task.QuotaSettled && task.ChargedCount > 0 && task.OwnerID != "admin" {
			key, ok, err := s.loadAuthKeyTx(tx, task.OwnerID)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			if ok {
				updateImageTaskQuota(&key, task.ChargedCount, true)
				if err := s.saveAuthKeyTx(tx, key); err != nil {
					return nil, nil, nil, nil, err
				}
			}
		}
		task.Status, task.Error, task.Terminal = "canceled", "canceled", true
		task.StageCode, task.StageLabel = imageTaskStage(task.Status)
		task.RequestedCount = max(1, task.RequestedCount)
		if task.Mode == "edit" {
			task.RequestedCount = 1
		}
		task.SucceededCount = min(task.RequestedCount, len(task.Data))
		task.PendingCount, task.FailedCount = 0, max(0, task.RequestedCount-task.SucceededCount)
		task.DurationMS = time.Since(parseTaskCreatedAt(task.CreatedAt)).Milliseconds()
		task.ElapsedMS = task.DurationMS
		task.ChargedCount, task.QuotaSettled = 0, true
		task.UpdatedAt = nowISO()
		if err := s.saveImageTaskTx(tx, *task); err != nil {
			return nil, nil, nil, nil, err
		}
		canceled = append(canceled, id)
		keys = append(keys, imageTaskKey{task.OwnerID, id})
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, nil, nil, err
	}
	return canceled, keys, skipped, missing, nil
}

// Read only the requested owner's tasks; administrative requests may span all
// owners. SQL filters prevent each task poll from decoding the entire history.
func (s *Store) listImageTasks(owner string, admin bool, ids []string) ([]ImageTask, error) {
	parts, args := []string{}, []any{}
	if !admin {
		args = append(args, owner)
		parts = append(parts, "owner_id="+s.bind(len(args)))
	}
	if len(ids) > 0 {
		start := len(args) + 1
		for _, id := range ids {
			args = append(args, id)
		}
		parts = append(parts, "id IN ("+s.placeholders(len(ids), start)+")")
	}
	where := ""
	if len(parts) > 0 {
		where = "WHERE " + strings.Join(parts, " AND ") + " "
	}
	return s.readImageTaskRows(s.db, where+"ORDER BY ordinal,owner_id,id", args...)
}
