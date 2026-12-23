package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"
)

func (s *Server) acquireImageProxyRoute(ctx context.Context, selected proxyRoute) (proxyRoute, func(), error) {
	return s.acquireImageProxyRouteExcluding(ctx, selected, nil)
}

func (s *Server) acquireImageProxyRouteExcluding(ctx context.Context, selected proxyRoute, excluded map[string]bool) (proxyRoute, func(), error) {
	return s.reserveImageProxy(ctx, selected, excluded, nil)
}

func (s *Server) reserveImageProxy(ctx context.Context, selected proxyRoute, excluded map[string]bool, beforeWait func() error) (proxyRoute, func(), error) {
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
	err = s.imageEgressQueue.acquireWithWait(ctx, groupID, beforeWait, func() (bool, error) {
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

type imageEgressSlot struct {
	route   proxyRoute
	release func()
}

// A route may be bound to one account or group, so we must select the
// account first. Under contention, give its lease back before sleeping.
// Once the proxy is available, revalidate the same account with a single
// non-waiting transaction. Never wait for one resource while holding another.
func (s *Server) waitImageResources(ctx context.Context, model, resolution string, excluded map[string]bool) (Account, error) {
	for {
		start := time.Now()
		wait, done := imageWaitContext(ctx, "account_queue_ms")
		a, err := s.waitImageAccount(wait, model, resolution, excluded)
		done()
		if err != nil {
			return Account{}, imageQueueDeadline(err, "image_account_queue_timeout", "等待可用生图账号", start)
		}
		selected, err := s.selectedProxyRouteForAccount(a)
		if err != nil {
			return Account{}, errors.Join(err, s.store.releaseImageAccount(a))
		}
		start = time.Now()
		wait, done = imageWaitContext(ctx, "proxy_queue_ms")
		yielded := false
		route, release, err := s.reserveImageProxy(wait, selected, nil, func() error {
			if err := s.store.releaseImageAccount(a); err != nil {
				return err
			}
			yielded = true
			imageTimingFrom(ctx).add("proxy_queue_yields", 1)
			return nil
		})
		done()
		if err != nil {
			if !yielded {
				err = errors.Join(err, s.store.releaseImageAccount(a))
			}
			return Account{}, imageQueueDeadline(err, "image_proxy_queue_timeout", "等待可用生图代理出口", start)
		}
		if yielded {
			wait, done = imageWaitContext(ctx, "account_queue_ms")
			fresh, err := s.store.acquireImageAccountForID(wait, isCodexImageRequest(model, resolution), codexPlanTypeFromModel(model), excluded, s.imageConcurrency(), imageLeaseTTL, a.ID)
			done()
			if err != nil {
				release()
				if errors.Is(err, errImageSlotsBusy) || errors.Is(err, errNoImageAccount) || errors.Is(err, errNoCodexImageAccount) || errors.Is(err, errImageUploadLimited) {
					continue
				}
				return Account{}, imageDeadline(err, "image_account_queue_timeout", "重新申请生图账号")
			}
			if fresh.Proxy != a.Proxy || fresh.GroupID != a.GroupID || imageIdentity(fresh) != imageIdentity(a) {
				release()
				if err := s.store.releaseImageAccount(fresh); err != nil {
					return Account{}, err
				}
				continue
			}
			a = fresh
		}
		a.imageEgress = &imageEgressSlot{route, release}
		return a, nil
	}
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

func (s *Server) formatProxyRouteLabel(route proxyRoute) string {
	if route.URL == "" {
		return "直连"
	}
	if route.NodeID != "" {
		return "代理节点 " + truncateText(route.NodeID, 80)
	}
	return "代理出口"
}

type imageProxyTrackerKey struct{}

type imageProxyTracker struct {
	mu      sync.Mutex
	proxies []string
}

func (t *imageProxyTracker) add(p string) {
	p = strings.TrimSpace(p)
	if p == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, existing := range t.proxies {
		if existing == p {
			return
		}
	}
	t.proxies = append(t.proxies, p)
}

func (t *imageProxyTracker) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.proxies) == 0 {
		return ""
	}
	return strings.Join(t.proxies, ", ")
}

func withImageProxyTracker(ctx context.Context, tracker *imageProxyTracker) context.Context {
	if tracker == nil {
		return ctx
	}
	return context.WithValue(ctx, imageProxyTrackerKey{}, tracker)
}

func imageProxyTrackerFromContext(ctx context.Context) *imageProxyTracker {
	if ctx == nil {
		return nil
	}
	if t, ok := ctx.Value(imageProxyTrackerKey{}).(*imageProxyTracker); ok {
		return t
	}
	return nil
}

func recordImageProxyAttempt(ctx context.Context, label string) {
	imageTimingFrom(ctx).recordProxyNode(label)
	if t := imageProxyTrackerFromContext(ctx); t != nil {
		t.add(label)
	}
}
