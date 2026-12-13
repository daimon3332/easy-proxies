package config

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"easy_proxies/internal/proxychain"
	"easy_proxies/internal/subfetch"

	"gopkg.in/yaml.v3"
)

// Config describes the high level settings for the proxy pool server.
type Config struct {
	Mode                string                    `yaml:"mode"`
	Listener            ListenerConfig            `yaml:"listener"`
	MultiPort           MultiPortConfig           `yaml:"multi_port"`
	Pool                PoolConfig                `yaml:"pool"`
	Management          ManagementConfig          `yaml:"management"`
	SubscriptionRefresh SubscriptionRefreshConfig `yaml:"subscription_refresh"`
	GeoIP               GeoIPConfig               `yaml:"geoip"`
	Log                 LogConfig                 `yaml:"log"`
	WebDAV              WebDAVConfig              `yaml:"webdav"`
	ChainProfiles       []proxychain.Profile      `yaml:"chain_profiles,omitempty" json:"chain_profiles,omitempty"`
	Nodes               []NodeConfig              `yaml:"nodes"`
	NodesFile           string                    `yaml:"nodes_file"`    // 节点文件路径，每行一个 URI
	Subscriptions       []string                  `yaml:"subscriptions"` // 订阅链接列表
	ExternalIP          string                    `yaml:"external_ip"`   // 外部 IP 地址，用于导出时替换 0.0.0.0
	LogLevel            string                    `yaml:"log_level"`
	SkipCertVerify      bool                      `yaml:"skip_cert_verify"` // 全局跳过 SSL 证书验证

	filePath string `yaml:"-"` // 配置文件路径，用于保存
}

type WebDAVConfig struct {
	Address  string `yaml:"address" json:"address"`
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
	Folder   string `yaml:"folder" json:"folder"`
}

const DefaultWebDAVFolder = "/easy_proxies"

// Port allocator skip log. Populated when sequential allocation has to advance
// past ports occupied by external processes. Process-wide singleton because
// only one pool runs at a time, and avoids embedding a mutex in Config.
var (
	portSkipsMu sync.RWMutex
	portSkips   []uint16
	portSkipsAt time.Time
)

// RecordPortSkips replaces the latest skipped-port log. Pass nil/empty to clear.
func RecordPortSkips(skips []uint16) {
	portSkipsMu.Lock()
	defer portSkipsMu.Unlock()
	if len(skips) == 0 {
		portSkips = nil
		portSkipsAt = time.Time{}
		return
	}
	portSkips = append(portSkips[:0], skips...)
	portSkipsAt = time.Now()
}

// LastPortSkips returns the latest skipped-port list and its timestamp.
func LastPortSkips() ([]uint16, time.Time) {
	portSkipsMu.RLock()
	defer portSkipsMu.RUnlock()
	if len(portSkips) == 0 {
		return nil, time.Time{}
	}
	out := make([]uint16, len(portSkips))
	copy(out, portSkips)
	return out, portSkipsAt
}

// LogConfig controls log output and rotation.
type LogConfig struct {
	Output     string `yaml:"output"`      // 日志输出: "stdout", "file", 默认 "stdout"
	File       string `yaml:"file"`        // 日志文件路径，默认 "logs/easy_proxies.log"
	MaxSize    int    `yaml:"max_size"`    // 单个日志文件最大 MB，默认 50
	MaxBackups int    `yaml:"max_backups"` // 保留旧日志文件个数，默认 3
	MaxAge     int    `yaml:"max_age"`     // 保留旧日志文件天数，默认 7
	Compress   bool   `yaml:"compress"`    // 是否压缩旧日志，默认 false
}

// GeoIPConfig controls GeoIP-based region routing.
type GeoIPConfig struct {
	Enabled            bool          `yaml:"enabled"`              // 是否启用 GeoIP 地域分区
	DatabasePath       string        `yaml:"database_path"`        // GeoLite2-Country.mmdb 文件路径
	Listen             string        `yaml:"listen"`               // GeoIP 路由监听地址，默认使用 listener 配置
	Port               uint16        `yaml:"port"`                 // GeoIP 路由监听端口，默认 1221
	AutoUpdateEnabled  bool          `yaml:"auto_update_enabled"`  // 是否启用自动更新数据库
	AutoUpdateInterval time.Duration `yaml:"auto_update_interval"` // 自动更新间隔，默认 24 小时
}

// ListenerConfig defines how the HTTP/SOCKS5 mixed proxy should listen for clients.
type ListenerConfig struct {
	Address  string `yaml:"address"`
	Port     uint16 `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// PoolConfig configures scheduling + failure handling.
type PoolConfig struct {
	Mode              string        `yaml:"mode"`
	FailureThreshold  int           `yaml:"failure_threshold"`
	BlacklistDuration time.Duration `yaml:"blacklist_duration"`
	RotationInterval  time.Duration `yaml:"rotation_interval"`
}

// MultiPortConfig defines address/credential defaults for multi-port mode.
type MultiPortConfig struct {
	Address  string `yaml:"address"`
	BasePort uint16 `yaml:"base_port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// ManagementConfig controls the monitoring HTTP endpoint.
type ManagementConfig struct {
	Enabled      *bool  `yaml:"enabled"`
	Listen       string `yaml:"listen"`
	ProbeTarget  string `yaml:"probe_target"`
	Password     string `yaml:"password"` // WebUI 访问密码，为空则不需要密码
	PprofEnabled bool   `yaml:"pprof_enabled,omitempty"`
}

// SubscriptionRefreshConfig controls subscription auto-refresh and reload settings.
type SubscriptionRefreshConfig struct {
	Enabled            bool          `yaml:"enabled"`              // 是否启用定时刷新
	Interval           time.Duration `yaml:"interval"`             // 刷新间隔，默认 1 小时
	Timeout            time.Duration `yaml:"timeout"`              // 获取订阅的超时时间
	HealthCheckTimeout time.Duration `yaml:"health_check_timeout"` // 新节点健康检查超时
	DrainTimeout       time.Duration `yaml:"drain_timeout"`        // 旧实例排空超时时间
	MinAvailableNodes  int           `yaml:"min_available_nodes"`  // 最少可用节点数，低于此值不切换
	Test204            *bool         `yaml:"test_204,omitempty" json:"test_204,omitempty"`
	SiteTargets        []string      `yaml:"site_targets,omitempty" json:"site_targets,omitempty"`
}

func (c SubscriptionRefreshConfig) Test204Enabled() bool {
	return c.Test204 == nil || *c.Test204
}

// NodeSource indicates where a node configuration originated from.
type NodeSource string

const (
	NodeSourceInline       NodeSource = "inline"       // Defined directly in config.yaml nodes array
	NodeSourceFile         NodeSource = "nodes_file"   // Loaded from external nodes file
	NodeSourceSubscription NodeSource = "subscription" // Fetched from subscription URL
)

// NodeConfig describes a single upstream proxy endpoint expressed as URI.
type NodeConfig struct {
	Name           string     `yaml:"name" json:"name"`
	URI            string     `yaml:"uri" json:"uri"`
	ChainProfileID string     `yaml:"chain_profile_id,omitempty" json:"chain_profile_id,omitempty"`
	Port           uint16     `yaml:"port,omitempty" json:"port,omitempty"`
	Username       string     `yaml:"username,omitempty" json:"username,omitempty"`
	Password       string     `yaml:"password,omitempty" json:"password,omitempty"`
	Source         NodeSource `yaml:"-" json:"source,omitempty"` // Runtime only, not persisted
}

// NodeKey returns a unique identifier for the node based on its URI.
// This is used to preserve port assignments across reloads.
func (n *NodeConfig) NodeKey() string {
	return n.URI + "\x00" + n.ChainProfileID
}

// Load reads YAML config from disk and applies defaults/validation.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	cfg.filePath = path

	// Resolve nodes_file path relative to config file directory
	if cfg.NodesFile != "" && !filepath.IsAbs(cfg.NodesFile) {
		configDir := filepath.Dir(path)
		cfg.NodesFile = filepath.Join(configDir, cfg.NodesFile)
	}

	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ExtractNodeName extracts a human-readable name from a proxy URI.
// For standard URIs (vless://, ss://, trojan://), it extracts from the URL fragment (#name).
// For vmess:// URIs, it base64-decodes the payload and extracts the "ps" field.
func ExtractNodeName(uri string) string {
	uri = strings.TrimSpace(uri)

	// Handle vmess:// specially - it's base64-encoded JSON, not a standard URL
	if strings.HasPrefix(uri, "vmess://") {
		payload := strings.TrimPrefix(uri, "vmess://")
		// Remove any fragment that might be appended
		if idx := strings.Index(payload, "#"); idx != -1 {
			payload = payload[:idx]
		}
		payload = strings.TrimSpace(payload)
		// Try standard base64 first, then raw/URL-safe variants
		var decoded []byte
		var err error
		decoded, err = base64.StdEncoding.DecodeString(payload)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(payload)
		}
		if err != nil {
			decoded, err = base64.RawURLEncoding.DecodeString(payload)
		}
		if err == nil {
			var vmess struct {
				PS string `json:"ps"`
			}
			if json.Unmarshal(decoded, &vmess) == nil && vmess.PS != "" {
				return strings.TrimSpace(vmess.PS)
			}
		}
		return ""
	}

	// For standard URIs, extract from URL fragment (#name)
	if idx := strings.LastIndex(uri, "#"); idx != -1 && idx < len(uri)-1 {
		fragment := uri[idx+1:]
		if decoded, err := url.QueryUnescape(fragment); err == nil && decoded != "" {
			return strings.TrimSpace(decoded)
		}
		return strings.TrimSpace(fragment)
	}

	return ""
}

// NormalizeMode validates and canonicalizes a runtime mode string.
func NormalizeMode(mode string) (string, error) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return "multi-port", nil
	}
	if mode == "multi_port" {
		return "multi-port", nil
	}
	switch mode {
	case "pool", "multi-port", "hybrid":
		return mode, nil
	default:
		return "", fmt.Errorf("unsupported mode %q (use 'pool', 'multi-port', or 'hybrid')", mode)
	}
}

// RequiresNodePorts reports whether this mode allocates a dedicated listener
// port for each pooled node.
func (c *Config) RequiresNodePorts() bool {
	return c != nil && (c.Mode == "multi-port" || c.Mode == "hybrid")
}

func (c *Config) normalize() error {
	profiles, err := proxychain.NormalizeProfiles(c.ChainProfiles)
	if err != nil {
		return err
	}
	c.ChainProfiles = profiles
	mode, err := NormalizeMode(c.Mode)
	if err != nil {
		return err
	}
	c.Mode = mode
	if c.Listener.Address == "" {
		c.Listener.Address = "0.0.0.0"
	}
	if c.Listener.Port == 0 {
		c.Listener.Port = 2323
	}
	if c.Pool.Mode == "" {
		c.Pool.Mode = "rotate"
	}
	if c.Pool.FailureThreshold <= 0 {
		c.Pool.FailureThreshold = 2
	}
	if c.Pool.BlacklistDuration <= 0 {
		c.Pool.BlacklistDuration = 10 * time.Minute
	}
	if c.Pool.RotationInterval <= 0 {
		c.Pool.RotationInterval = 2 * time.Minute
	}
	if c.MultiPort.Address == "" {
		c.MultiPort.Address = "0.0.0.0"
	}
	if c.MultiPort.BasePort == 0 {
		c.MultiPort.BasePort = 24000
	}
	if c.Management.Listen == "" {
		c.Management.Listen = "127.0.0.1:9091"
	}
	if c.Management.ProbeTarget == "" {
		c.Management.ProbeTarget = "https://www.gstatic.com/generate_204"
	}
	if c.Management.Enabled == nil {
		defaultEnabled := true
		c.Management.Enabled = &defaultEnabled
	}

	// Subscription refresh defaults
	if c.SubscriptionRefresh.Interval <= 0 {
		c.SubscriptionRefresh.Interval = 24 * time.Hour
	}
	if c.SubscriptionRefresh.Timeout <= 0 {
		c.SubscriptionRefresh.Timeout = 30 * time.Second
	}
	if c.SubscriptionRefresh.HealthCheckTimeout <= 0 {
		c.SubscriptionRefresh.HealthCheckTimeout = 5 * time.Second
	}
	if c.SubscriptionRefresh.DrainTimeout <= 0 {
		c.SubscriptionRefresh.DrainTimeout = 30 * time.Second
	}
	if c.SubscriptionRefresh.MinAvailableNodes <= 0 {
		c.SubscriptionRefresh.MinAvailableNodes = 1
	}
	if strings.TrimSpace(c.WebDAV.Folder) == "" {
		c.WebDAV.Folder = DefaultWebDAVFolder
	}

	// Mark inline nodes with source
	for idx := range c.Nodes {
		c.Nodes[idx].Source = NodeSourceInline
	}

	// Load local node cache only. Network subscription fetching is handled by
	// the refresh/import services so config loading never blocks startup.
	nodesFilePath := c.NodesFile
	if nodesFilePath == "" && len(c.Subscriptions) > 0 {
		nodesFilePath = filepath.Join(filepath.Dir(c.filePath), "nodes.txt")
		c.NodesFile = nodesFilePath
	}
	if nodesFilePath != "" {
		fileNodes, err := loadNodesFromFile(nodesFilePath)
		if err != nil {
			if len(c.Subscriptions) == 0 || !os.IsNotExist(err) {
				return fmt.Errorf("load nodes from file %q: %w", nodesFilePath, err)
			}
		} else {
			source := NodeSourceFile
			if len(c.Subscriptions) > 0 {
				source = NodeSourceSubscription
			}
			for idx := range fileNodes {
				fileNodes[idx].Source = source
			}
			c.Nodes = append(c.Nodes, fileNodes...)
		}
	}

	usedPorts := make(map[uint16]bool)
	if c.Mode == "hybrid" {
		usedPorts[c.Listener.Port] = true
	}
	portCursor := uint32(c.MultiPort.BasePort)
	if portCursor == 0 {
		portCursor = 24000
	}
	for idx := range c.Nodes {
		c.Nodes[idx].Name = strings.TrimSpace(c.Nodes[idx].Name)
		c.Nodes[idx].URI = strings.TrimSpace(c.Nodes[idx].URI)

		if c.Nodes[idx].URI == "" {
			return fmt.Errorf("node %d is missing uri", idx)
		}
		if id := strings.TrimSpace(c.Nodes[idx].ChainProfileID); id != "" {
			profile, ok := proxychain.Find(c.ChainProfiles, id)
			if !ok {
				return fmt.Errorf("node %d references unknown chain profile %q", idx, id)
			}
			if !profile.Enabled {
				return fmt.Errorf("node %d references disabled chain profile %q", idx, id)
			}
			c.Nodes[idx].ChainProfileID = id
		}

		// Auto-extract name from URI if not provided
		if c.Nodes[idx].Name == "" {
			c.Nodes[idx].Name = ExtractNodeName(c.Nodes[idx].URI)
		}
		// Fallback to default name if still empty
		if c.Nodes[idx].Name == "" {
			c.Nodes[idx].Name = fmt.Sprintf("node-%d", idx)
		}

		if c.Mode == "multi-port" || c.Mode == "hybrid" {
			if c.Nodes[idx].Port > 0 {
				if usedPorts[c.Nodes[idx].Port] || (c.Mode == "hybrid" && c.Nodes[idx].Port == c.Listener.Port) || !IsPortAvailable(c.MultiPort.Address, c.Nodes[idx].Port) {
					log.Printf("⚠️  Port %d for node %q conflicts, will reassign", c.Nodes[idx].Port, c.Nodes[idx].Name)
					c.Nodes[idx].Port = 0
				} else {
					usedPorts[c.Nodes[idx].Port] = true
				}
			}
			if c.Nodes[idx].Port == 0 {
				for portCursor <= 65535 {
					candidate := uint16(portCursor)
					if !usedPorts[candidate] && IsPortAvailable(c.MultiPort.Address, candidate) {
						break
					}
					log.Printf("⚠️  Port %d is in use, trying next port", candidate)
					portCursor++
				}
				if portCursor > 65535 {
					return fmt.Errorf("no available ports found starting from %d", c.MultiPort.BasePort)
				}
				candidate := uint16(portCursor)
				c.Nodes[idx].Port = candidate
				usedPorts[candidate] = true
				portCursor++
			}
			if c.Nodes[idx].Username == "" {
				c.Nodes[idx].Username = c.MultiPort.Username
				c.Nodes[idx].Password = c.MultiPort.Password
			}
			continue
		}

		// Pool mode shares cfg.Listener.Port across all nodes; individual nodes
		// do not bind dedicated multi-port listeners.
		c.Nodes[idx].Port = 0
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}

	// Log config defaults
	c.normalizeLogConfig()
	if err := c.validateChainProfileLoops(); err != nil {
		return err
	}

	return nil
}

// BuildPortMap creates a mapping from node URI to port for existing nodes.
// This is used to preserve port assignments when reloading configuration.
func (c *Config) BuildPortMap() map[string]uint16 {
	portMap := make(map[string]uint16)
	for _, node := range c.Nodes {
		if node.Port > 0 {
			portMap[node.NodeKey()] = node.Port
		}
	}
	return portMap
}

// NormalizeWithPortMap applies defaults and validation, preserving port assignments
// for nodes that exist in the provided port map.
func (c *Config) NormalizeWithPortMap(portMap map[string]uint16) error {
	profiles, err := proxychain.NormalizeProfiles(c.ChainProfiles)
	if err != nil {
		return err
	}
	c.ChainProfiles = profiles
	mode, err := NormalizeMode(c.Mode)
	if err != nil {
		return err
	}
	c.Mode = mode
	if c.Listener.Address == "" {
		c.Listener.Address = "0.0.0.0"
	}
	if c.Listener.Port == 0 {
		c.Listener.Port = 2323
	}
	if c.Pool.Mode == "" {
		c.Pool.Mode = "rotate"
	}
	if c.Pool.FailureThreshold <= 0 {
		c.Pool.FailureThreshold = 2
	}
	if c.Pool.BlacklistDuration <= 0 {
		c.Pool.BlacklistDuration = 10 * time.Minute
	}
	if c.Pool.RotationInterval <= 0 {
		c.Pool.RotationInterval = 2 * time.Minute
	}
	if c.MultiPort.Address == "" {
		c.MultiPort.Address = "0.0.0.0"
	}
	if c.MultiPort.BasePort == 0 {
		c.MultiPort.BasePort = 24000
	}
	if c.Management.Listen == "" {
		c.Management.Listen = "127.0.0.1:9091"
	}
	if c.Management.ProbeTarget == "" {
		c.Management.ProbeTarget = "https://www.gstatic.com/generate_204"
	}
	if c.Management.Enabled == nil {
		defaultEnabled := true
		c.Management.Enabled = &defaultEnabled
	}
	if c.SubscriptionRefresh.Interval <= 0 {
		c.SubscriptionRefresh.Interval = 24 * time.Hour
	}
	if c.SubscriptionRefresh.Timeout <= 0 {
		c.SubscriptionRefresh.Timeout = 30 * time.Second
	}
	if c.SubscriptionRefresh.HealthCheckTimeout <= 0 {
		c.SubscriptionRefresh.HealthCheckTimeout = 5 * time.Second
	}
	if c.SubscriptionRefresh.DrainTimeout <= 0 {
		c.SubscriptionRefresh.DrainTimeout = 30 * time.Second
	}
	if c.SubscriptionRefresh.MinAvailableNodes <= 0 {
		c.SubscriptionRefresh.MinAvailableNodes = 1
	}
	if strings.TrimSpace(c.WebDAV.Folder) == "" {
		c.WebDAV.Folder = DefaultWebDAVFolder
	}

	// Build set of ports already assigned so we never duplicate ports in one config.
	usedPorts := make(map[uint16]bool)
	if c.Mode == "hybrid" {
		usedPorts[c.Listener.Port] = true
	}
	portCursor := uint32(c.MultiPort.BasePort)
	if portCursor == 0 {
		portCursor = 24000
	}

	// First pass: normalize nodes and keep any already valid port assignments.
	for idx := range c.Nodes {
		c.Nodes[idx].Name = strings.TrimSpace(c.Nodes[idx].Name)
		c.Nodes[idx].URI = strings.TrimSpace(c.Nodes[idx].URI)
		if c.Nodes[idx].URI == "" {
			return fmt.Errorf("node %d is missing uri", idx)
		}
		if id := strings.TrimSpace(c.Nodes[idx].ChainProfileID); id != "" {
			profile, ok := proxychain.Find(c.ChainProfiles, id)
			if !ok || !profile.Enabled {
				return fmt.Errorf("node %d references unavailable chain profile %q", idx, id)
			}
			c.Nodes[idx].ChainProfileID = id
		}

		// Auto-extract name from URI if not provided
		if c.Nodes[idx].Name == "" {
			c.Nodes[idx].Name = ExtractNodeName(c.Nodes[idx].URI)
		}
		if c.Nodes[idx].Name == "" {
			c.Nodes[idx].Name = fmt.Sprintf("node-%d", idx)
		}

		if c.Mode == "multi-port" || c.Mode == "hybrid" {
			if c.Nodes[idx].Port > 0 {
				if usedPorts[c.Nodes[idx].Port] || (c.Mode == "hybrid" && c.Nodes[idx].Port == c.Listener.Port) || !IsPortAvailable(c.MultiPort.Address, c.Nodes[idx].Port) {
					log.Printf("⚠️  Port %d for node %q conflicts, will reassign", c.Nodes[idx].Port, c.Nodes[idx].Name)
					c.Nodes[idx].Port = 0
				} else {
					usedPorts[c.Nodes[idx].Port] = true
				}
				continue
			}

			nodeKey := c.Nodes[idx].NodeKey()
			if existingPort, ok := portMap[nodeKey]; ok && existingPort > 0 {
				if usedPorts[existingPort] || (c.Mode == "hybrid" && existingPort == c.Listener.Port) || !IsPortAvailable(c.MultiPort.Address, existingPort) {
					log.Printf("⚠️  Preserved port %d for node %q conflicts, will reassign", existingPort, c.Nodes[idx].Name)
					c.Nodes[idx].Port = 0
				} else {
					c.Nodes[idx].Port = existingPort
					usedPorts[existingPort] = true
					log.Printf("✅ Preserved port %d for node %q", existingPort, c.Nodes[idx].Name)
				}
			}
		}
	}

	// Second pass: assign new ports for nodes without preserved ports.
	for idx := range c.Nodes {
		if c.Nodes[idx].Port == 0 && (c.Mode == "multi-port" || c.Mode == "hybrid") {
			// Find next available port that's not used
			for portCursor <= 65535 {
				candidate := uint16(portCursor)
				if !usedPorts[candidate] && IsPortAvailable(c.MultiPort.Address, candidate) {
					break
				}
				log.Printf("⚠️  Port %d is in use, trying next port", candidate)
				portCursor++
			}
			if portCursor > 65535 {
				return fmt.Errorf("no available ports found starting from %d", c.MultiPort.BasePort)
			}
			candidate := uint16(portCursor)
			c.Nodes[idx].Port = candidate
			usedPorts[candidate] = true
			log.Printf("📌 Assigned new port %d for node %q", candidate, c.Nodes[idx].Name)
			portCursor++
		} else if !c.RequiresNodePorts() {
			c.Nodes[idx].Port = 0
		}

		// Apply default credentials
		if c.Mode == "multi-port" || c.Mode == "hybrid" {
			if c.Nodes[idx].Username == "" {
				c.Nodes[idx].Username = c.MultiPort.Username
				c.Nodes[idx].Password = c.MultiPort.Password
			}
		}
	}

	if c.LogLevel == "" {
		c.LogLevel = "info"
	}

	c.normalizeLogConfig()
	if err := c.validateChainProfileLoops(); err != nil {
		return err
	}

	return nil
}

func (c *Config) validateChainProfileLoops() error {
	localPorts := make(map[uint16]struct{}, len(c.Nodes)+2)
	if c.Listener.Port != 0 {
		localPorts[c.Listener.Port] = struct{}{}
	}
	for _, node := range c.Nodes {
		if node.Port != 0 {
			localPorts[node.Port] = struct{}{}
		}
	}
	if _, rawPort, err := net.SplitHostPort(c.Management.Listen); err == nil {
		if port, parseErr := strconv.ParseUint(rawPort, 10, 16); parseErr == nil {
			localPorts[uint16(port)] = struct{}{}
		}
	}
	for _, profile := range c.ChainProfiles {
		for index, hop := range profile.Hops {
			parsed, err := url.Parse(hop.URI)
			if err != nil || !isLocalProxyHost(parsed.Hostname()) {
				continue
			}
			if _, blocked := localPorts[proxyDefaultPort(parsed)]; blocked {
				return fmt.Errorf("chain profile %q hop %d points to an easy_proxies local port", profile.Name, index+1)
			}
		}
	}
	return nil
}

func isLocalProxyHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func proxyDefaultPort(parsed *url.URL) uint16 {
	if rawPort := parsed.Port(); rawPort != "" {
		port, _ := strconv.ParseUint(rawPort, 10, 16)
		return uint16(port)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		return 80
	case "https":
		return 443
	default:
		return 0
	}
}

// normalizeLogConfig applies defaults to the log config.
func (c *Config) normalizeLogConfig() {
	if c.Log.Output == "" {
		c.Log.Output = "stdout"
	}
	if c.Log.File == "" {
		c.Log.File = "logs/easy_proxies.log"
	}
	// Resolve relative log file path against config dir
	if c.filePath != "" && !filepath.IsAbs(c.Log.File) {
		c.Log.File = filepath.Join(filepath.Dir(c.filePath), c.Log.File)
	}
	if c.Log.MaxSize <= 0 {
		c.Log.MaxSize = 50
	}
	if c.Log.MaxBackups <= 0 {
		c.Log.MaxBackups = 3
	}
	if c.Log.MaxAge <= 0 {
		c.Log.MaxAge = 7
	}
}

// ManagementEnabled reports whether the monitoring endpoint should run.
func (c *Config) ManagementEnabled() bool {
	if c.Management.Enabled == nil {
		return true
	}
	return *c.Management.Enabled
}

// loadNodesFromFile reads a nodes file where each line is a proxy URI
// Lines starting with # are comments, empty lines are ignored
func loadNodesFromFile(path string) ([]NodeConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseNodesFromContent(string(data))
}

// loadNodesFromSubscription fetches and parses nodes from a subscription URL
// Supports multiple formats: base64 encoded, plain text, clash yaml, etc.
func loadNodesFromSubscription(subURL string, timeout time.Duration) ([]NodeConfig, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	body, err := subfetch.Fetch(context.Background(), subURL, subfetch.Options{
		Timeout: timeout,
	})
	if err != nil {
		return nil, fmt.Errorf("fetch subscription: %w", err)
	}
	content := string(body)

	// Try to detect and parse different formats
	return parseSubscriptionContent(content)
}

// parseSubscriptionContent tries to parse subscription content in various formats (optimized)
func parseSubscriptionContent(content string) ([]NodeConfig, error) {
	content = strings.TrimSpace(content)

	// Quick check for YAML format (check first 16384 chars for "proxies:")
	sampleSize := 16384
	if len(content) < sampleSize {
		sampleSize = len(content)
	}
	if strings.Contains(content[:sampleSize], "proxies:") {
		return parseClashYAML(content)
	}

	// Check if it's base64 encoded (common for v2ray subscriptions)
	if decoded, ok := decodeBase64Subscription(content); ok {
		content = string(decoded)
	}

	// Parse as plain text (one URI per line)
	return parseNodesFromContent(content)
}

// ParseSubscriptionContent parses subscription content in various formats (base64, plain text, Clash YAML).
// This is exported for use by the subscription manager.
func ParseSubscriptionContent(content string) ([]NodeConfig, error) {
	return parseSubscriptionContent(content)
}

// parseNodesFromContent parses nodes from plain text content (one URI per line)
func parseNodesFromContent(content string) ([]NodeConfig, error) {
	var nodes []NodeConfig
	lines := strings.Split(content, "\n")

	for _, line := range lines {
		line = strings.TrimSpace(line)

		// Skip empty lines and comments
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Check if it's a valid proxy URI
		if IsProxyURI(line) {
			nodes = append(nodes, NodeConfig{
				URI: line,
			})
		}
	}

	return nodes, nil
}

// isBase64 checks if a string looks like base64 encoded content (optimized version)
func isBase64(s string) bool {
	_, ok := decodeBase64Subscription(s)
	return ok
}

func decodeBase64Subscription(s string) ([]byte, bool) {
	// Remove whitespace
	s = strings.TrimSpace(s)
	if len(s) == 0 {
		return nil, false
	}

	// Remove newlines for checking
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, " ", "")

	// Quick check: if it contains proxy URI schemes, it's not base64
	if strings.Contains(s, "://") {
		return nil, false
	}

	// Check character set before trying decoders.
	// This is much faster than trying to decode
	for _, c := range s {
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '+' || c == '/' || c == '-' || c == '_' || c == '=') {
			return nil, false
		}
	}

	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if decoded, err := enc.DecodeString(s); err == nil && containsProxyURI(string(decoded)) {
			return decoded, true
		}
	}

	if rem := len(s) % 4; rem != 0 {
		padded := s + strings.Repeat("=", 4-rem)
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
			if decoded, err := enc.DecodeString(padded); err == nil && containsProxyURI(string(decoded)) {
				return decoded, true
			}
		}
	}

	return nil, false
}

// IsProxyURI checks if a string is a valid proxy URI
func IsProxyURI(s string) bool {
	schemes := []string{"vmess://", "vless://", "trojan://", "ss://", "ssr://", "hysteria://", "hysteria2://", "hy2://", "tuic://", "socks4://", "socks5://", "socks://", "http://", "https://", "anytls://"}
	lower := strings.ToLower(s)
	for _, scheme := range schemes {
		if strings.HasPrefix(lower, scheme) {
			return true
		}
	}
	return false
}

func containsProxyURI(s string) bool {
	schemes := []string{"vmess://", "vless://", "trojan://", "ss://", "ssr://", "hysteria://", "hysteria2://", "hy2://", "tuic://", "socks4://", "socks5://", "socks://", "http://", "https://", "anytls://"}
	lower := strings.ToLower(s)
	for _, scheme := range schemes {
		if strings.Contains(lower, scheme) {
			return true
		}
	}
	return false
}

// clashConfig represents a minimal Clash configuration for parsing proxies
// flexInt handles YAML values that may be either int or quoted string.
type flexInt int

func (fi *flexInt) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var intVal int
	if err := unmarshal(&intVal); err == nil {
		*fi = flexInt(intVal)
		return nil
	}
	var strVal string
	if err := unmarshal(&strVal); err != nil {
		return fmt.Errorf("cannot unmarshal port: expected int or string")
	}
	parsed, err := strconv.Atoi(strVal)
	if err != nil {
		return fmt.Errorf("cannot parse port %q as int: %w", strVal, err)
	}
	*fi = flexInt(parsed)
	return nil
}

// flexBool handles Clash/Mihomo fields that are often emitted as bools,
// quoted bools, or 0/1 numbers depending on the subscription provider.
type flexBool bool

func (fb *flexBool) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var boolVal bool
	if err := unmarshal(&boolVal); err == nil {
		*fb = flexBool(boolVal)
		return nil
	}

	var intVal int
	if err := unmarshal(&intVal); err == nil {
		switch intVal {
		case 0:
			*fb = false
			return nil
		case 1:
			*fb = true
			return nil
		default:
			return fmt.Errorf("cannot parse bool from int %d", intVal)
		}
	}

	var strVal string
	if err := unmarshal(&strVal); err != nil {
		return fmt.Errorf("cannot unmarshal bool: expected bool, 0/1, or string")
	}

	switch strings.ToLower(strings.TrimSpace(strVal)) {
	case "", "false", "0", "no", "n", "off":
		*fb = false
		return nil
	case "true", "1", "yes", "y", "on":
		*fb = true
		return nil
	default:
		return fmt.Errorf("cannot parse bool %q", strVal)
	}
}

type clashConfig struct {
	Proxies []clashProxy `yaml:"proxies"`
}

type clashProxy struct {
	Name              string                 `yaml:"name"`
	Type              string                 `yaml:"type"`
	Server            string                 `yaml:"server"`
	Port              flexInt                `yaml:"port"`
	Ports             string                 `yaml:"ports"`
	UUID              string                 `yaml:"uuid"`
	Password          string                 `yaml:"password"`
	Cipher            string                 `yaml:"cipher"`
	AlterId           flexInt                `yaml:"alterId"`
	Network           string                 `yaml:"network"`
	TLS               flexBool               `yaml:"tls"`
	SkipCertVerify    flexBool               `yaml:"skip-cert-verify"`
	ServerName        string                 `yaml:"servername"`
	SNI               string                 `yaml:"sni"`
	Flow              string                 `yaml:"flow"`
	UDP               flexBool               `yaml:"udp"`
	UDPOverTCP        flexBool               `yaml:"udp-over-tcp"`
	WSOpts            *clashWSOptions        `yaml:"ws-opts"`
	GrpcOpts          *clashGrpcOptions      `yaml:"grpc-opts"`
	RealityOpts       *clashRealityOptions   `yaml:"reality-opts"`
	ClientFingerprint string                 `yaml:"client-fingerprint"`
	Obfs              string                 `yaml:"obfs"`
	ObfsPassword      string                 `yaml:"obfs-password"`
	Plugin            string                 `yaml:"plugin"`
	PluginOpts        map[string]interface{} `yaml:"plugin-opts"`
	// TUIC-specific fields
	ALPN                 []string `yaml:"alpn"`
	CongestionController string   `yaml:"congestion-controller"`
	UDPRelayMode         string   `yaml:"udp-relay-mode"`
}

type clashWSOptions struct {
	Path    string            `yaml:"path"`
	Headers map[string]string `yaml:"headers"`
}

type clashGrpcOptions struct {
	GrpcServiceName string `yaml:"grpc-service-name"`
}

type clashRealityOptions struct {
	PublicKey string `yaml:"public-key"`
	ShortID   string `yaml:"short-id"`
}

// parseClashYAML parses Clash YAML format and converts to NodeConfig
func parseClashYAML(content string) ([]NodeConfig, error) {
	var clash clashConfig
	if err := yaml.Unmarshal([]byte(content), &clash); err != nil {
		return nil, fmt.Errorf("parse clash yaml: %w", err)
	}

	var nodes []NodeConfig
	for _, proxy := range clash.Proxies {
		uri := convertClashProxyToURI(proxy)
		if uri != "" {
			nodes = append(nodes, NodeConfig{
				Name: proxy.Name,
				URI:  uri,
			})
		}
	}

	return nodes, nil
}

// convertClashProxyToURI converts a Clash proxy config to a standard URI
func convertClashProxyToURI(p clashProxy) string {
	switch strings.ToLower(p.Type) {
	case "vmess":
		return buildVMessURI(p)
	case "vless":
		return buildVLESSURI(p)
	case "trojan":
		return buildTrojanURI(p)
	case "anytls":
		return buildAnyTLSURI(p)
	case "ss", "shadowsocks":
		return buildShadowsocksURI(p)
	case "hysteria2", "hy2":
		return buildHysteria2URI(p)
	case "tuic":
		return buildTUICURI(p)
	default:
		return ""
	}
}

func buildVMessURI(p clashProxy) string {
	params := url.Values{}
	if p.Network != "" && p.Network != "tcp" {
		params.Set("type", p.Network)
	}
	if p.TLS {
		params.Set("security", "tls")
		if p.ServerName != "" {
			params.Set("sni", p.ServerName)
		} else if p.SNI != "" {
			params.Set("sni", p.SNI)
		}
	}
	if p.WSOpts != nil {
		if p.WSOpts.Path != "" {
			params.Set("path", p.WSOpts.Path)
		}
		if host, ok := p.WSOpts.Headers["Host"]; ok {
			params.Set("host", host)
		}
	}
	if p.ClientFingerprint != "" {
		params.Set("fp", p.ClientFingerprint)
	}

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	return fmt.Sprintf("vmess://%s@%s:%d%s#%s", p.UUID, p.Server, int(p.Port), query, url.QueryEscape(p.Name))
}

func buildVLESSURI(p clashProxy) string {
	params := url.Values{}
	params.Set("encryption", "none")

	if p.Network != "" && p.Network != "tcp" {
		params.Set("type", p.Network)
	}
	if p.Flow != "" {
		params.Set("flow", p.Flow)
	}
	if p.TLS {
		params.Set("security", "tls")
		if p.ServerName != "" {
			params.Set("sni", p.ServerName)
		} else if p.SNI != "" {
			params.Set("sni", p.SNI)
		}
	}
	if p.RealityOpts != nil {
		params.Set("security", "reality")
		if p.RealityOpts.PublicKey != "" {
			params.Set("pbk", p.RealityOpts.PublicKey)
		}
		if p.RealityOpts.ShortID != "" {
			params.Set("sid", p.RealityOpts.ShortID)
		}
		if p.ServerName != "" {
			params.Set("sni", p.ServerName)
		}
	}
	if p.WSOpts != nil {
		if p.WSOpts.Path != "" {
			params.Set("path", p.WSOpts.Path)
		}
		if host, ok := p.WSOpts.Headers["Host"]; ok {
			params.Set("host", host)
		}
	}
	if p.GrpcOpts != nil && p.GrpcOpts.GrpcServiceName != "" {
		params.Set("serviceName", p.GrpcOpts.GrpcServiceName)
	}
	if p.ClientFingerprint != "" {
		params.Set("fp", p.ClientFingerprint)
	}

	return fmt.Sprintf("vless://%s@%s:%d?%s#%s", p.UUID, p.Server, int(p.Port), params.Encode(), url.QueryEscape(p.Name))
}

func buildTrojanURI(p clashProxy) string {
	params := url.Values{}
	if p.ServerName != "" {
		params.Set("sni", p.ServerName)
	} else if p.SNI != "" {
		params.Set("sni", p.SNI)
	}
	if p.SkipCertVerify {
		params.Set("allowInsecure", "1")
	}
	if p.Network != "" && p.Network != "tcp" {
		params.Set("type", p.Network)
	}
	if p.WSOpts != nil {
		if p.WSOpts.Path != "" {
			params.Set("path", p.WSOpts.Path)
		}
		if host, ok := p.WSOpts.Headers["Host"]; ok {
			params.Set("host", host)
		}
	}
	if p.ClientFingerprint != "" {
		params.Set("fp", p.ClientFingerprint)
	}

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	return fmt.Sprintf("trojan://%s@%s:%d%s#%s", p.Password, p.Server, int(p.Port), query, url.QueryEscape(p.Name))
}

func buildAnyTLSURI(p clashProxy) string {
	params := url.Values{}
	if p.ServerName != "" {
		params.Set("sni", p.ServerName)
	} else if p.SNI != "" {
		params.Set("sni", p.SNI)
	}
	if p.SkipCertVerify {
		params.Set("allowInsecure", "1")
	}
	if p.ClientFingerprint != "" {
		params.Set("fp", p.ClientFingerprint)
	}

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	return fmt.Sprintf("anytls://%s@%s:%d%s#%s", p.Password, p.Server, int(p.Port), query, url.QueryEscape(p.Name))
}

func buildShadowsocksURI(p clashProxy) string {
	params := url.Values{}
	plugin := strings.ToLower(strings.TrimSpace(p.Plugin))
	if plugin == "obfs" {
		plugin = "obfs-local"
	}
	if plugin != "" {
		params.Set("plugin", plugin)
		if plugin == "obfs-local" {
			pluginOpts := make([]string, 0, 2)
			if mode := clashPluginOption(p.PluginOpts, "mode"); mode != "" {
				pluginOpts = append(pluginOpts, "obfs="+mode)
			}
			if host := clashPluginOption(p.PluginOpts, "host"); host != "" {
				pluginOpts = append(pluginOpts, "obfs-host="+host)
			}
			if len(pluginOpts) > 0 {
				params.Set("plugin_opts", strings.Join(pluginOpts, ";"))
			}
		}
	}
	if p.UDPOverTCP {
		params.Set("udp-over-tcp", "1")
	}

	userInfo := base64.StdEncoding.EncodeToString([]byte(p.Cipher + ":" + p.Password))
	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}
	return fmt.Sprintf("ss://%s@%s:%d%s#%s", userInfo, p.Server, int(p.Port), query, url.QueryEscape(p.Name))
}

func clashPluginOption(options map[string]interface{}, key string) string {
	if options == nil {
		return ""
	}
	value, ok := options[key]
	if !ok {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func buildHysteria2URI(p clashProxy) string {
	params := url.Values{}
	if p.ServerName != "" {
		params.Set("sni", p.ServerName)
	} else if p.SNI != "" {
		params.Set("sni", p.SNI)
	}
	if p.SkipCertVerify {
		params.Set("insecure", "1")
	}
	if p.Obfs != "" {
		params.Set("obfs", p.Obfs)
		if p.ObfsPassword != "" {
			params.Set("obfs-password", p.ObfsPassword)
		}
	}
	if strings.TrimSpace(p.Ports) != "" {
		params.Set("ports", normalizeHysteria2PortsValue(strings.TrimSpace(p.Ports)))
	}

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	port := int(p.Port)
	if port <= 0 {
		port = 443
	}

	return fmt.Sprintf("hysteria2://%s@%s:%d%s#%s", p.Password, p.Server, port, query, url.QueryEscape(p.Name))
}

func normalizeHysteria2PortsValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}

	parts := strings.Split(value, ",")
	normalized := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, ":") {
			normalized = append(normalized, part)
			continue
		}
		if strings.Count(part, "-") == 1 {
			normalized = append(normalized, strings.Replace(part, "-", ":", 1))
			continue
		}
		normalized = append(normalized, part)
	}

	return strings.Join(normalized, ",")
}

func buildTUICURI(p clashProxy) string {
	params := url.Values{}
	if p.ServerName != "" {
		params.Set("sni", p.ServerName)
	} else if p.SNI != "" {
		params.Set("sni", p.SNI)
	}
	if p.SkipCertVerify {
		params.Set("allowInsecure", "1")
	}
	if p.CongestionController != "" {
		params.Set("congestion_control", p.CongestionController)
	}
	if p.UDPRelayMode != "" {
		params.Set("udp_relay_mode", p.UDPRelayMode)
	}
	if len(p.ALPN) > 0 {
		params.Set("alpn", strings.Join(p.ALPN, ","))
	}

	query := ""
	if len(params) > 0 {
		query = "?" + params.Encode()
	}

	// TUIC URI format: tuic://uuid:password@server:port?params#name
	return fmt.Sprintf("tuic://%s:%s@%s:%d%s#%s", p.UUID, p.Password, p.Server, int(p.Port), query, url.QueryEscape(p.Name))
}

// FilePath returns the config file path.
func (c *Config) FilePath() string {
	if c == nil {
		return ""
	}
	return c.filePath
}

// SetFilePath sets the config file path (used when creating config programmatically).
func (c *Config) SetFilePath(path string) {
	if c != nil {
		c.filePath = path
	}
}

func (c *Config) BackupYAML() ([]byte, error) {
	if c == nil {
		return nil, errors.New("config is nil")
	}
	backup := *c
	backup.filePath = ""
	backup.NodesFile = ""
	backup.Subscriptions = append([]string(nil), c.Subscriptions...)
	backup.ChainProfiles = append([]proxychain.Profile(nil), c.ChainProfiles...)
	backup.Nodes = append([]NodeConfig(nil), c.Nodes...)
	return yaml.Marshal(&backup)
}

func DecodeBackupYAML(data []byte, path string) (*Config, error) {
	var restored Config
	if err := yaml.Unmarshal(data, &restored); err != nil {
		return nil, fmt.Errorf("decode backup config: %w", err)
	}
	nodes := append([]NodeConfig(nil), restored.Nodes...)
	restored.Nodes = nil
	restored.NodesFile = ""
	restored.filePath = path
	if err := restored.NormalizeWithPortMap(nil); err != nil {
		return nil, fmt.Errorf("validate backup config: %w", err)
	}
	for i := range nodes {
		nodes[i].Name = strings.TrimSpace(nodes[i].Name)
		nodes[i].URI = strings.TrimSpace(nodes[i].URI)
		if nodes[i].URI == "" {
			return nil, fmt.Errorf("validate backup config: node %d is missing uri", i)
		}
		if nodes[i].Name == "" {
			nodes[i].Name = ExtractNodeName(nodes[i].URI)
		}
		if nodes[i].Name == "" {
			nodes[i].Name = fmt.Sprintf("node-%d", i)
		}
	}
	restored.Nodes = nodes
	return &restored, nil
}

func (c *Config) SaveFull() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if c.filePath == "" {
		return errors.New("config file path is unknown")
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := writeFileWithLock(c.filePath, data, 0o644); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

// writeNodesToFile writes nodes to a file (one URI per line) with file locking.
func writeNodesToFile(path string, nodes []NodeConfig) error {
	var lines []string
	for _, node := range nodes {
		lines = append(lines, node.URI)
	}
	content := strings.Join(lines, "\n")
	if len(lines) > 0 {
		content += "\n"
	}
	// Use file locking for safe concurrent writes
	return writeFileWithLock(path, []byte(content), 0o644)
}

// SaveNodes persists nodes to their appropriate locations based on source.
// - subscription/nodes_file nodes → nodes.txt (or configured nodes_file)
// - inline nodes → config.yaml nodes array
// Config.yaml structure (subscriptions, nodes_file) is preserved.
func (c *Config) SaveNodes() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if c.filePath == "" {
		return errors.New("config file path is unknown")
	}

	// Separate nodes by source
	var inlineNodes []NodeConfig
	var fileNodes []NodeConfig

	for _, node := range c.Nodes {
		// Create a clean copy without runtime fields for saving
		cleanNode := NodeConfig{
			Name:           node.Name,
			URI:            node.URI,
			ChainProfileID: node.ChainProfileID,
			Port:           node.Port,
			Username:       node.Username,
			Password:       node.Password,
		}
		switch node.Source {
		case NodeSourceInline:
			inlineNodes = append(inlineNodes, cleanNode)
		case NodeSourceFile, NodeSourceSubscription:
			fileNodes = append(fileNodes, cleanNode)
		default:
			// Default to file nodes for unknown source
			fileNodes = append(fileNodes, cleanNode)
		}
	}

	// Write file-based nodes to nodes.txt
	if len(fileNodes) > 0 || c.NodesFile != "" {
		nodesFilePath := c.NodesFile
		if nodesFilePath == "" {
			nodesFilePath = filepath.Join(filepath.Dir(c.filePath), "nodes.txt")
		}
		if err := writeNodesToFile(nodesFilePath, fileNodes); err != nil {
			return fmt.Errorf("write nodes file %q: %w", nodesFilePath, err)
		}
	}

	// Update config.yaml nodes array (including clearing it when all inline nodes are deleted)
	{
		// Read original config to preserve structure
		data, err := os.ReadFile(c.filePath)
		if err != nil {
			return fmt.Errorf("read config: %w", err)
		}
		var saveCfg Config
		if err := yaml.Unmarshal(data, &saveCfg); err != nil {
			return fmt.Errorf("decode config: %w", err)
		}
		// Update only the inline nodes
		saveCfg.Nodes = inlineNodes

		newData, err := yaml.Marshal(&saveCfg)
		if err != nil {
			return fmt.Errorf("encode config: %w", err)
		}
		// Use file locking for safe concurrent writes
		if err := writeFileWithLock(c.filePath, newData, 0o644); err != nil {
			return fmt.Errorf("write config: %w", err)
		}
	}

	return nil
}

// Save is deprecated, use SaveNodes instead.
// This method is kept for backward compatibility but now delegates to SaveNodes.
func (c *Config) Save() error {
	return c.SaveNodes()
}

// SaveSettings persists only config settings (external_ip, probe_target, skip_cert_verify)
// without touching nodes.txt. Use this for settings API updates.
func (c *Config) SaveSettings() error {
	if c == nil {
		return errors.New("config is nil")
	}
	if c.filePath == "" {
		return errors.New("config file path is unknown")
	}

	data, err := os.ReadFile(c.filePath)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	var saveCfg Config
	if err := yaml.Unmarshal(data, &saveCfg); err != nil {
		return fmt.Errorf("decode config: %w", err)
	}

	saveCfg.ExternalIP = c.ExternalIP
	saveCfg.Management.ProbeTarget = c.Management.ProbeTarget
	saveCfg.SkipCertVerify = c.SkipCertVerify
	saveCfg.Log = c.Log
	saveCfg.Subscriptions = c.Subscriptions
	saveCfg.SubscriptionRefresh = c.SubscriptionRefresh
	saveCfg.GeoIP = c.GeoIP
	saveCfg.Mode = c.Mode
	saveCfg.Listener = c.Listener
	saveCfg.MultiPort = c.MultiPort
	saveCfg.Pool = c.Pool
	saveCfg.Management = c.Management
	saveCfg.WebDAV = c.WebDAV
	saveCfg.ChainProfiles = append([]proxychain.Profile(nil), c.ChainProfiles...)

	newData, err := yaml.Marshal(&saveCfg)
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}

	// Use file locking for safe concurrent writes
	if err := writeFileWithLock(c.filePath, newData, 0o644); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

// IsPortAvailable checks if a port is available for binding.
func IsPortAvailable(address string, port uint16) bool {
	if port == 0 {
		return false
	}
	addr := fmt.Sprintf("%s:%d", address, port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// ClashAPIListen returns the opt-in embedded Clash API address; empty disables it.
func ClashAPIListen() string {
	return strings.TrimSpace(os.Getenv("EASY_PROXIES_CLASH_API_LISTEN"))
}

// writeFileWithLock replaces a file atomically, falling back to an exclusive
// in-place write when the platform refuses the rename (e.g. sharing violations).
func writeFileWithLock(path string, data []byte, perm os.FileMode) error {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	tmpPath, err := writeTempFile(path, data, perm)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err == nil {
		return nil
	}
	_ = os.Remove(tmpPath)
	return writeFileInPlace(path, data, perm)
}

func writeTempFile(path string, data []byte, perm os.FileMode) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	name := f.Name()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(name, perm)
	}
	if err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("write temp file: %w", err)
	}
	return name, nil
}

func writeFileInPlace(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("open file: %w", err)
	}
	defer f.Close()

	// Acquire exclusive lock
	if err := lockFile(f); err != nil {
		return fmt.Errorf("lock file: %w", err)
	}
	defer unlockFile(f)

	// Write data
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write file: %w", err)
	}

	// Ensure data is written to disk
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync file: %w", err)
	}

	return nil
}
