package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestRegisterProxyNodeNameFilter(t *testing.T) {
	for _, name := range []string{"香港300 中继 BGP", "台湾01", "台灣", "臺灣", "HK-01", "hk02", "Tw-01", "tw02", "Hong Kong", "HongKong", "Taiwan", "🇭🇰 01", "🇹🇼 01", "不代理", "官网 https://example.com", "官網"} {
		if allowRegisterProxyNode(ProxyNode{Name: name}) {
			t.Errorf("excluded name allowed: %s", name)
		}
	}
	for _, name := range []string{"日本01", "新加坡", "美国节点", "Japan", "US-01", "", "node-a"} {
		if !allowRegisterProxyNode(ProxyNode{Name: name}) {
			t.Errorf("eligible name excluded: %s", name)
		}
	}
}

func TestRegisterProxyFilterAppliesBeforeRotationAndFailover(t *testing.T) {
	for _, strategy := range []string{"round_robin", "request_random", "time_window"} {
		t.Run(strategy, func(t *testing.T) {
			s := pendingRecoveryTestServer(t)
			inputs := []proxyNodeInput{}
			for i, name := range []string{"香港", "日本", "HK", "台湾", "TW", "不代理", "官网", "美国节点"} {
				inputs = append(inputs, proxyNodeInput{Name: name, URL: fmt.Sprintf("http://127.0.0.1:%d", 19001+i)})
			}
			group, err := s.store.SaveProxyGroup(proxyGroupInput{Name: "register", Strategy: strategy, Nodes: inputs})
			if err != nil {
				t.Fatal(err)
			}
			ref := "group:" + group.ID
			s.register.cfg.Proxy = ref
			for i := 0; i < 12; i++ {
				route, err := s.register.accountRepairProxyRoute(context.Background())
				if err != nil || (route.NodeID != group.Nodes[1].ID && route.NodeID != group.Nodes[7].ID) {
					t.Fatalf("filtered selection: %+v err=%v", route, err)
				}
				if strategy == "round_robin" && route.NodeID != group.Nodes[[]int{1, 7}[i%2]].ID {
					t.Fatal("rotation did not use eligible nodes in order")
				}
			}
			first := proxyRoute{URL: group.Nodes[1].URL, NodeID: group.Nodes[1].ID}
			next, err := s.register.nextRegisterMFAProxy(ref, first, map[string]bool{first.URL: true})
			if err != nil || next.NodeID != group.Nodes[7].ID {
				t.Fatalf("failover selected excluded node: %+v err=%v", next, err)
			}
			next, err = s.register.nextRegisterMFAProxy(ref, first, map[string]bool{first.URL: true, next.URL: true})
			if err != nil || next.NodeID != "" {
				t.Fatal("exhausted failover used excluded nodes")
			}
			// The same saved group remains usable by ordinary requests.
			s.proxyCursor = 0
			general, err := s.resolveProxyRoute(proxyReference{Mode: "group", GroupID: group.ID})
			if err != nil || (strategy == "round_robin" && general.NodeID != group.Nodes[0].ID) {
				t.Fatal("registration filter changed ordinary proxy selection")
			}
			groups, _ := s.store.LoadProxyGroups()
			if len(groups[0].Nodes) != len(inputs) || !groups[0].Nodes[0].Enabled {
				t.Fatal("registration filter modified stored nodes")
			}
		})
	}
}

func TestRegisterProxyFilterFailsWhenAllNodesExcluded(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	group, err := s.store.SaveProxyGroup(proxyGroupInput{Name: "excluded", Nodes: []proxyNodeInput{{Name: "HK", URL: "http://127.0.0.1:19101"}, {Name: "官网", URL: "http://127.0.0.1:19102"}}})
	if err != nil {
		t.Fatal(err)
	}
	route, err := s.register.resolveRegisterProxy("group:" + group.ID)
	if err == nil || route.URL != "" || !strings.Contains(err.Error(), "没有可用的注册节点") {
		t.Fatalf("exhausted group silently selected a route: %+v err=%v", route, err)
	}
}

func TestRepairInheritedProxyGroupsApplyNameFilter(t *testing.T) {
	s := pendingRecoveryTestServer(t)
	group, err := s.store.SaveProxyGroup(proxyGroupInput{Name: "inherited", Nodes: []proxyNodeInput{{Name: "TW", URL: "http://127.0.0.1:19201"}, {Name: "日本", URL: "http://127.0.0.1:19202"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.SaveProxyDefaults(proxyReference{Mode: "group", GroupID: group.ID}, nil); err != nil {
		t.Fatal(err)
	}
	for _, assignment := range []string{"", "group:" + group.ID} {
		route, err := s.selectedProxyRouteForAccountFiltered(Account{Proxy: assignment}, allowRegisterProxyNode)
		if err != nil || route.NodeID != group.Nodes[1].ID {
			t.Fatalf("inherited repair route: %+v err=%v", route, err)
		}
	}
}
