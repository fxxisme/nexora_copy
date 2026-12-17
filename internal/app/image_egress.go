package app

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

func (s *Server) acquireImageProxyRoute(ctx context.Context, selected proxyRoute) (proxyRoute, func(), error) {
	return s.acquireImageProxyRouteExcluding(ctx, selected, nil)
}

func (s *Server) acquireImageProxyRouteExcluding(ctx context.Context, selected proxyRoute, excluded map[string]bool) (proxyRoute, func(), error) {
	noop := func() {}
	if err := ctx.Err(); err != nil {
		return proxyRoute{}, nil, &proxyConnectionError{cause: err}
	}
	if selected.NodeID == "" || s.store == nil {
		return selected, noop, nil
	}
	var groupID string
	err := s.store.db.QueryRowContext(ctx, "SELECT group_id FROM app_proxy_nodes WHERE id="+s.store.bind(1), selected.NodeID).Scan(&groupID)
	if errors.Is(err, sql.ErrNoRows) {
		err = errors.New("代理组没有可用的生图节点")
	}
	if err != nil {
		return proxyRoute{}, nil, &proxyConnectionError{cause: err}
	}
	var route proxyRoute
	release := noop
	err = s.imageEgressQueue.acquire(ctx, groupID, func() (bool, error) {
		candidates, err := s.store.imageProxyCandidates(ctx, groupID, selected.NodeID, excluded)
		if err != nil {
			return false, err
		}
		s.imageEgressMu.Lock()
		defer s.imageEgressMu.Unlock()
		if err := ctx.Err(); err != nil {
			return false, err
		}
		for _, node := range candidates {
			key := imageProxyRouteKey(node.ID, node.URL)
			if node.ImageConcurrencyLimit > 0 && s.imageEgressInflight[key] >= node.ImageConcurrencyLimit {
				continue
			}
			route = proxyRoute{URL: node.URL, NodeID: node.ID, Bound: selected.Bound}
			if node.ImageConcurrencyLimit > 0 {
				if s.imageEgressInflight == nil {
					s.imageEgressInflight = make(map[string]int)
				}
				s.imageEgressInflight[key]++
				release = sync.OnceFunc(func() { s.releaseImageProxyRoute(groupID, key) })
			}
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return proxyRoute{}, nil, &proxyConnectionError{cause: err}
	}
	return route, release, nil
}

// Re-read only the selected group when its head wakes. Nodes may have been
// disabled, moved or had their URLs and limits changed while waiting.
func (s *Store) imageProxyCandidates(ctx context.Context, groupID, selected string, excluded map[string]bool) ([]ProxyNode, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT g.enabled,n.id,n.url,n.enabled,n.image_concurrency_limit,n.health_state,n.checked_at
		FROM app_proxy_nodes n JOIN app_proxy_groups g ON g.id=n.group_id
		WHERE n.group_id=`+s.bind(1)+` ORDER BY CASE WHEN n.id=`+s.bind(2)+` THEN 0 ELSE 1 END,n.ordinal,n.id`, groupID, selected)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now()
	var candidates []ProxyNode
	found := false
	for rows.Next() {
		var enabled bool
		var node ProxyNode
		if err := rows.Scan(&enabled, &node.ID, &node.URL, &node.Enabled, &node.ImageConcurrencyLimit, &node.Health.State, &node.Health.CheckedAt); err != nil {
			return nil, err
		}
		if !enabled {
			return nil, errors.New("代理组已禁用")
		}
		found = found || node.ID == selected
		if node.Enabled && !excluded[node.URL] && !recentlyUnhealthyProxyNode(node, now) {
			candidates = append(candidates, node)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found || len(candidates) == 0 {
		return nil, errors.New("代理组没有可用的生图节点")
	}
	return candidates, nil
}

func imageProxyRouteKey(nodeID, proxyURL string) string { return nodeID + "\x00" + proxyURL }

func (s *Server) releaseImageProxyRoute(groupID, key string) {
	s.imageEgressMu.Lock()
	if s.imageEgressInflight[key] <= 1 {
		delete(s.imageEgressInflight, key)
	} else {
		s.imageEgressInflight[key]--
	}
	s.imageEgressMu.Unlock()
	s.imageEgressQueue.notify(groupID)
}
