package app

import (
	"database/sql"
	"encoding/json"
)

func logMetrics(detail map[string]any) (string, int64, string) {
	return strAny(detail["request_id"], ""), int64(intAny(detail["duration_ms"], 0)), strAny(detail["error_code"], "")
}

func (s *Store) migrateLogMetrics(tx *sql.Tx) error {
	if err := s.addMissingColumns(tx, "app_logs", "request_id TEXT NOT NULL DEFAULT ''", "duration_ms BIGINT NOT NULL DEFAULT 0", "error_code TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	var cursor int64
	type row struct {
		seq int64
		raw string
	}
	for {
		rows, err := tx.Query("SELECT seq,payload FROM app_logs WHERE seq>"+s.bind(1)+" ORDER BY seq LIMIT 200", cursor)
		if err != nil {
			return err
		}
		var batch []row
		for rows.Next() {
			var r row
			if err = rows.Scan(&r.seq, &r.raw); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			cursor = r.seq
			var item LogItem
			if json.Unmarshal([]byte(r.raw), &item) != nil {
				continue
			}
			request, duration, code := logMetrics(item.Detail)
			if request == "" && duration == 0 && code == "" {
				continue
			}
			if _, err = tx.Exec("UPDATE app_logs SET request_id="+s.bind(1)+",duration_ms="+s.bind(2)+",error_code="+s.bind(3)+" WHERE seq="+s.bind(4), request, duration, code, r.seq); err != nil {
				return err
			}
		}
	}
	return execStatements(tx, `CREATE INDEX IF NOT EXISTS app_logs_request_idx ON app_logs(request_id,seq) WHERE request_id<>''`, `CREATE INDEX IF NOT EXISTS app_logs_error_idx ON app_logs(error_code,seq) WHERE error_code<>''`)
}
