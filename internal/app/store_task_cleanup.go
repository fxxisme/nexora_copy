package app

import (
	"context"
	"strings"
	"time"
)

func (s *Store) deleteExpiredTasks(ctx context.Context, cutoff time.Time) (int64, error) {
	const terminal = "status IN ('success','partial_success','error','canceled')"
	const batch = 250
	var removed int64
	var owner, id string
	for {
		query := "SELECT owner_id,id,updated_at FROM app_image_tasks WHERE " + terminal
		var args []any
		if owner != "" || id != "" {
			query += " AND (owner_id,id)>(" + s.placeholders(2, 1) + ")"
			args = []any{owner, id}
		}
		rows, err := s.db.QueryContext(ctx, query+" ORDER BY owner_id,id LIMIT 250", args...)
		if err != nil {
			return removed, err
		}
		args = nil
		var tuples []string
		n := 0
		for rows.Next() {
			var raw string
			if err := rows.Scan(&owner, &id, &raw); err != nil {
				rows.Close()
				return removed, err
			}
			n++
			// Legacy timestamps may have offsets or use the space-separated format.
			if t, err := parseTimeAny(raw); err == nil && t.Before(cutoff) {
				tuples = append(tuples, "("+s.placeholders(3, len(args)+1)+")")
				args = append(args, owner, id, raw)
			}
		}
		if err := rows.Err(); err != nil {
			return removed, err
		}
		if len(args) > 0 {
			res, err := s.db.ExecContext(ctx, "DELETE FROM app_image_tasks WHERE "+terminal+" AND (owner_id,id,updated_at) IN (VALUES "+strings.Join(tuples, ",")+")", args...)
			if err != nil {
				return removed, err
			}
			count, err := res.RowsAffected()
			if err != nil {
				return removed, err
			}
			removed += count
		}
		if n < batch {
			return removed, nil
		}
	}
}
