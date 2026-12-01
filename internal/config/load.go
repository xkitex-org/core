package config

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultPort    = 8888
	maxConfigBytes = 1 << 20
)

// Settings 是 core 内部使用的启动配置，不作为业务公共 API。
type Settings struct {
	ServiceName string
	Port        int
	consul      *consulReader
}

// Load 在启动时读取固定入口及其引用配置，合并校验后返回服务启动参数。
func Load(ctx context.Context, lookup func(string) (string, bool)) (settings Settings, err error) {
	return LoadWithLogging(ctx, lookup, nil)
}

// LoadWithLogging 在全部配置合并和端口校验通过后，仅向显式传入的 logger 下发 logging 节。
func LoadWithLogging(ctx context.Context, lookup func(string) (string, bool), configure func([]byte) error) (Settings, error) {
	return LoadWithComponents(ctx, lookup, configure, nil)
}

// Component 保存内部扩展配置协议，不向业务暴露整个配置对象。
type Component struct {
	Name      string
	Configure func([]byte) error
}

// LoadWithComponents 向显式组件单次传入各自合并配置，不暴露其他配置节。
func LoadWithComponents(ctx context.Context, lookup func(string) (string, bool), configureLogging, configureMonitor func([]byte) error, additional ...Component) (settings Settings, err error) {
	return NewStore().Apply(ctx, lookup, configureLogging, configureMonitor, additional...)
}

// readSnapshot 强制校验身份及 Consul 端点，读取并合并全部文件后生成不可变快照。
func readSnapshot(ctx context.Context, lookup func(string) (string, bool), logf func(string, ...any)) (*snapshot, error) {
	if lookup == nil {
		return nil, fmt.Errorf("core: environment reader is nil")
	}
	id, err := loadIdentity(lookup)
	if err != nil {
		return nil, err
	}
	service, podUid, err := registrySettings(lookup)
	if err != nil {
		return nil, err
	}
	rawToken, _ := lookup("X_CONSUL_TOKEN")
	token := strings.TrimSpace(rawToken)
	if token == "" {
		return nil, fmt.Errorf("core: X_CONSUL_TOKEN is required")
	}
	if strings.ContainsAny(token, "\r\n") {
		return nil, fmt.Errorf("core: X_CONSUL_TOKEN contains invalid characters")
	}
	addresses, err := discoverAgents(ctx, service, podUid)
	if err != nil {
		return nil, err
	}
	var unavailable error
	for _, address := range addresses {
		value, err := readSnapshotFromAgent(ctx, id, address, token, logf)
		if err == nil {
			return value, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !errors.Is(err, errAgentConnection) {
			return nil, err
		}
		logf("core: Consul Agent 连接失败：service=[%s] agent=[%s] error=[%v]", id.name, address, err)
		unavailable = err
	}
	return nil, fmt.Errorf("core: all Consul Agents for %s are unreachable: %w", service, unavailable)
}

func readSnapshotFromAgent(ctx context.Context, id identity, address, token string, logf func(string, ...any)) (*snapshot, error) {
	const timeout = 10 * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	logf("core: 启动配置来源：service=[%s] consul=[http://%s] entry=[%s]", id.name, address, id.key)
	reader, err := newConsulReader(address, token)
	if err != nil {
		return nil, err
	}
	defer reader.transport.CloseIdleConnections()
	application, err := loadApplicationLogged(ctx, id.key, reader.read, logf)
	if err != nil {
		return nil, err
	}
	port, err := parsePort(application.values)
	if err != nil {
		return nil, fmt.Errorf("core: configuration %q: %w", id.key, err)
	}
	body, err := yaml.Marshal(application.values)
	if err != nil {
		return nil, fmt.Errorf("core: 合并配置编码失败")
	}
	logf("core: 已选定 Consul Agent：service=[%s] agent=[%s]", id.name, address)
	return &snapshot{
		entryKey:    id.key,
		settings:    Settings{ServiceName: id.name, Port: port, consul: reader},
		application: application,
		body:        body,
	}, nil
}

// parsePort 从合并后的配置提取服务端口，仅在端口缺省时使用默认值。
func parsePort(application map[string]any) (int, error) {
	value, exists := application["service"]
	if !exists {
		return defaultPort, nil
	}
	service, ok := value.(map[string]any)
	if !ok {
		return 0, fmt.Errorf("service must be a YAML object")
	}
	value, exists = service["port"]
	if !exists {
		return defaultPort, nil
	}
	port, ok := value.(int)
	if !ok || port < 1 || port > 65535 {
		return 0, fmt.Errorf("service.port must be an integer between 1 and 65535")
	}
	return port, nil
}
