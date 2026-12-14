package main

import (
	"log/slog"
	"os"
	"strconv"
	"strings"
)

// applyEnv lets environment variables override the config file, so container
// platforms (Helm, Compose) can switch modes without editing YAML. Secrets such
// as the Redis password should come from here, not the config file.
//
//	LOXY_STATE_BACKEND     memory | redis
//	LOXY_REDIS_ADDR        host:port
//	LOXY_REDIS_USERNAME
//	LOXY_REDIS_PASSWORD
//	LOXY_REDIS_DB          number
//	LOXY_REDIS_TLS         true | false
//	LOXY_REDIS_KEY_PREFIX
//	LOXY_REPLICA_ID        default: hostname (pod name)
//	LOXY_EPP_ENABLED       true | false
//	LOXY_DISCOVERY_SERVICE DNS name of a headless Service
func applyEnv(cfg *Config) {
	str := func(key string, dst *string) {
		if v, ok := os.LookupEnv(key); ok {
			*dst = strings.TrimSpace(v)
		}
	}
	boolean := func(key string, dst *bool) {
		if v, ok := os.LookupEnv(key); ok {
			b, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				slog.Warn("ignoring invalid boolean env", "key", key, "value", v)
				return
			}
			*dst = b
		}
	}
	str("LOXY_STATE_BACKEND", &cfg.State.Backend)
	str("LOXY_REDIS_ADDR", &cfg.State.Redis.Addr)
	str("LOXY_REDIS_USERNAME", &cfg.State.Redis.Username)
	str("LOXY_REDIS_PASSWORD", &cfg.State.Redis.Password)
	str("LOXY_REDIS_KEY_PREFIX", &cfg.State.Redis.KeyPrefix)
	str("LOXY_REPLICA_ID", &cfg.State.ReplicaID)
	str("LOXY_DISCOVERY_SERVICE", &cfg.Discovery.Service)
	boolean("LOXY_REDIS_TLS", &cfg.State.Redis.TLS)
	boolean("LOXY_EPP_ENABLED", &cfg.EPP.Enabled)
	if v, ok := os.LookupEnv("LOXY_REDIS_DB"); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			cfg.State.Redis.DB = n
		}
	}
}
