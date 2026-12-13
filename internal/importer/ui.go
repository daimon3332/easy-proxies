package importer

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	defaultUINodePageSize = 100
	maxUINodePageSize     = 120
)

func (s *Service) UISummary() (UISummary, error) {
	return s.store.uiSummary()
}

func (s *Service) ListUINodes(query UINodeListQuery) (UINodeListResponse, error) {
	query, err := normalizeUINodeListQuery(query)
	if err != nil {
		return UINodeListResponse{}, err
	}

	nodes, total, countries, tags, err := s.store.queryUINodes(query)
	if err != nil {
		return UINodeListResponse{}, err
	}
	nodes = s.syncRuntimePagePorts(nodes)
	items := make([]UINodeListItem, 0, len(nodes))
	for _, node := range nodes {
		items = append(items, uiNodeListItem(node))
	}

	return UINodeListResponse{
		Items:     items,
		Total:     total,
		Page:      query.Page,
		PageSize:  query.PageSize,
		Countries: countries,
		Tags:      tags,
		UpdatedAt: time.Now(),
	}, nil
}

func (s *Service) syncRuntimePagePorts(nodes []ManagedNode) []ManagedNode {
	if !s.requiresNodePorts() {
		for i := range nodes {
			if nodes[i].InPool || nodes[i].State == StateInPool {
				nodes[i].Port = 0
			}
		}
		return nodes
	}
	if s.store != nil {
		for i := range nodes {
			if !(nodes[i].InPool || nodes[i].State == StateInPool) || nodes[i].URI != "" {
				continue
			}
			if stored, ok := s.store.GetNode(nodes[i].ID); ok {
				nodes[i].URI = stored.URI
				nodes[i].ChainProfileID = stored.ChainProfileID
			}
		}
	}
	resolver, ok := s.nodeMgr.(NodePortResolver)
	if !ok {
		return s.syncRuntimeNodes(nodes)
	}
	keys := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if (node.InPool || node.State == StateInPool) && node.URI != "" {
			keys = append(keys, node.URI+"\x00"+node.ChainProfileID)
		}
	}
	if len(keys) == 0 {
		return nodes
	}
	ports, err := resolver.ResolveNodePorts(context.Background(), keys)
	if err != nil {
		return nodes
	}
	for i := range nodes {
		if port, ok := ports[nodes[i].URI+"\x00"+nodes[i].ChainProfileID]; ok {
			nodes[i].Port = port
		}
	}
	return nodes
}

func (s *Service) UIPortPreview(limit int) ([]UIPortPreviewItem, error) {
	if limit <= 0 {
		limit = 80
	}
	if limit > 200 {
		limit = 200
	}

	nodes := s.syncRuntimeNodes(s.store.ListPoolNodes())
	if len(nodes) > limit {
		nodes = nodes[:limit]
	}
	items := make([]UIPortPreviewItem, 0, len(nodes))
	for _, node := range nodes {
		items = append(items, UIPortPreviewItem{
			Name:        node.Name,
			TagPrefix:   node.TagPrefix,
			CountryCode: node.CountryCode,
			Port:        node.Port,
		})
	}
	return items, nil
}

func (s *Service) ReorderPoolBy(mode string) error {
	mode = strings.TrimSpace(mode)
	if mode != "country" && mode != "tag" && mode != "latency" {
		return fmt.Errorf("不支持的节点池排序方式 %q", mode)
	}
	nodes := s.syncRuntimeNodes(s.store.ListPoolNodes())
	sort.Slice(nodes, func(i, j int) bool {
		return compareUINodes(nodes[i], nodes[j], mode, "asc")
	})
	ids := make([]string, 0, len(nodes))
	for _, node := range nodes {
		ids = append(ids, node.ID)
	}
	return s.Reorder(ids)
}

func (s *Service) resolveBatchTestNodeIDs(req BatchTestRequest) ([]string, error) {
	if len(req.NodeIDs) > 0 {
		return uniqueNodeIDs(req.NodeIDs), nil
	}
	if len(req.Scopes) == 0 {
		return nil, fmt.Errorf("请选择节点")
	}

	scopes := make(map[string]struct{}, len(req.Scopes))
	for _, scope := range req.Scopes {
		scope = strings.TrimSpace(scope)
		switch scope {
		case "candidate", "pool", "failed":
			scopes[scope] = struct{}{}
		default:
			return nil, fmt.Errorf("不支持的测试范围 %q", scope)
		}
	}

	ids := make([]string, 0)
	for _, node := range s.store.ListNodes() {
		if _, ok := scopes["candidate"]; ok && node.State == StatePassed && !node.InPool {
			ids = append(ids, node.ID)
			continue
		}
		if _, ok := scopes["pool"]; ok && (node.InPool || node.State == StateInPool) {
			ids = append(ids, node.ID)
			continue
		}
		if _, ok := scopes["failed"]; ok && (node.State == StateFailed || node.State == StateBlocked) {
			ids = append(ids, node.ID)
		}
	}
	return ids, nil
}

func normalizeUINodeListQuery(query UINodeListQuery) (UINodeListQuery, error) {
	query.Scope = strings.TrimSpace(query.Scope)
	switch query.Scope {
	case "candidate", "pool", "failed", "all":
	default:
		return UINodeListQuery{}, fmt.Errorf("不支持的节点范围 %q", query.Scope)
	}
	query.Country = strings.TrimSpace(query.Country)
	query.Tag = strings.TrimSpace(query.Tag)
	query.Query = strings.ToLower(strings.TrimSpace(query.Query))
	query.Latency = strings.TrimSpace(query.Latency)
	query.Sort = strings.TrimSpace(query.Sort)
	if query.Sort == "" {
		query.Sort = "latency"
	}
	switch query.Sort {
	case "name", "latency", "country", "port", "tag":
	default:
		return UINodeListQuery{}, fmt.Errorf("不支持的排序字段 %q", query.Sort)
	}
	query.Order = strings.TrimSpace(query.Order)
	if query.Order == "" {
		query.Order = "asc"
	}
	if query.Order != "asc" && query.Order != "desc" {
		return UINodeListQuery{}, fmt.Errorf("不支持的排序方向 %q", query.Order)
	}
	if query.Page < 1 {
		query.Page = 1
	}
	if query.PageSize < 1 {
		query.PageSize = defaultUINodePageSize
	}
	if query.PageSize > maxUINodePageSize {
		query.PageSize = maxUINodePageSize
	}
	return query, nil
}

func matchesUIScope(node ManagedNode, scope string) bool {
	switch scope {
	case "candidate":
		return node.State == StatePassed && !node.InPool
	case "pool":
		return node.InPool || node.State == StateInPool
	case "failed":
		return node.State == StateFailed || node.State == StateBlocked
	default:
		return true
	}
}

func matchesUIFilters(node ManagedNode, query UINodeListQuery) bool {
	if query.Country != "" && node.CountryCode != query.Country {
		return false
	}
	if query.Tag != "" && node.TagPrefix != query.Tag {
		return false
	}
	if !matchesUILatency(node.LatencyMs, query.Latency) {
		return false
	}
	if query.Query == "" {
		return true
	}
	search := strings.ToLower(strings.Join([]string{
		node.Name,
		node.OriginalName,
		node.TagPrefix,
		node.CountryCode,
		node.CountryName,
		node.ImportSource,
		node.ImportFormat,
		string(node.State),
	}, " "))
	return strings.Contains(search, query.Query)
}

func matchesUILatency(latency int64, filter string) bool {
	switch filter {
	case "", "all":
		return true
	case "none":
		return latency <= 0
	case "0-500":
		return latency > 0 && latency <= 500
	case "500-1500":
		return latency > 500 && latency <= 1500
	case "1500+":
		return latency > 1500
	default:
		return false
	}
}

func compareUINodes(a, b ManagedNode, field, order string) bool {
	if emptyUIValue(a, field) != emptyUIValue(b, field) {
		return !emptyUIValue(a, field)
	}

	direction := 1
	if order == "desc" {
		direction = -1
	}
	compare := 0
	switch field {
	case "latency":
		compare = compareUIInts(a.LatencyMs, b.LatencyMs)
	case "country":
		compare = strings.Compare(a.CountryCode, b.CountryCode)
	case "port":
		compare = compareUIInts(int64(a.Port), int64(b.Port))
	case "tag":
		compare = strings.Compare(a.TagPrefix, b.TagPrefix)
	default:
		compare = strings.Compare(a.Name, b.Name)
	}
	if compare == 0 {
		compare = strings.Compare(a.Name, b.Name)
	}
	if compare == 0 {
		compare = strings.Compare(a.ID, b.ID)
	}
	return compare*direction < 0
}

func emptyUIValue(node ManagedNode, field string) bool {
	switch field {
	case "latency":
		return node.LatencyMs <= 0
	case "country":
		return node.CountryCode == ""
	case "port":
		return node.Port == 0
	case "tag":
		return node.TagPrefix == ""
	default:
		return node.Name == ""
	}
}

func uiNodeListItem(node ManagedNode) UINodeListItem {
	return UINodeListItem{
		ID:           node.ID,
		OriginalName: truncateUIString(node.OriginalName, 160),
		Name:         truncateUIString(node.Name, 160),
		TagPrefix:    truncateUIString(node.TagPrefix, 80),
		CountryCode:  truncateUIString(node.CountryCode, 16),
		CountryName:  truncateUIString(node.CountryName, 80),
		LatencyMs:    node.LatencyMs,
		Port:         node.Port,
		State:        node.State,
		InPool:       node.InPool,
		Order:        node.Order,
		LastError:    truncateUIString(node.LastError, 512),
	}
}

func truncateUIString(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "..."
}

func sortedUIValues(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func uniqueNodeIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	return result
}

func compareUIInts(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
