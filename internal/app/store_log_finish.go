package app

import (
	"database/sql"
	"encoding/json"
	"errors"
)

func (s *Store) finishCallLog(id, summary string, detail map[string]any) error {
	var seq int64
	var payload string
	err := s.db.QueryRow("SELECT seq,payload FROM app_logs WHERE id = "+s.bind(1)+" AND log_type='call' AND outcome='started' ORDER BY seq DESC LIMIT 1", id).Scan(&seq, &payload)
	// A deleted or already finished call must not be recreated.
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var item map[string]any
	if err = json.Unmarshal([]byte(payload), &item); err != nil {
		return err
	}
	if item == nil {
		return errors.New("empty call log")
	}
	mergeCallLog(item, summary, detail)
	data, err := json.Marshal(item)
	if err != nil {
		return err
	}
	merged, _ := item["detail"].(map[string]any)
	request, duration, code := logMetrics(merged)
	_, err = s.db.Exec("UPDATE app_logs SET payload="+s.bind(1)+", outcome="+s.bind(2)+", search_text="+s.bind(3)+",request_id="+s.bind(4)+",duration_ms="+s.bind(5)+",error_code="+s.bind(6)+" WHERE seq="+s.bind(7)+" AND outcome='started'", string(data), strAny(merged["status"], ""), callLogSearch(item), request, duration, code, seq)
	return err
}
