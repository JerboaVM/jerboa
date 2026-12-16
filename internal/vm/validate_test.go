//go:build linux

package vm

import (
	"strings"
	"testing"
	"time"
)

func TestValidateVMConfig(t *testing.T) {
	base := Config{ImagePath: "img.raw", Memory: "256M"}

	tests := []struct {
		name    string
		mutate  func(c *Config)
		wantErr bool
	}{
		{"valid minimal", func(*Config) {}, false},
		{"valid full", func(c *Config) {
			c.NetworkName = "jerboa-tap0"
			c.IPAddress = "10.0.0.2"
			c.GatewayIP = "10.0.0.1"
			c.SubnetMask = "24"
			c.PortMaps = []PortMap{{HostPort: 8080, GuestPort: 80, Protocol: ProtocolTCP}}
		}, false},
		{"missing image", func(c *Config) { c.ImagePath = "" }, true},
		{"missing memory", func(c *Config) { c.Memory = "" }, true},
		{"bad memory", func(c *Config) { c.Memory = "lots" }, true},
		{"memory plain int", func(c *Config) { c.Memory = "512" }, false},
		{"negative cpus", func(c *Config) { c.CPUs = -1 }, true},
		{"cpu weight at its bound", func(c *Config) { c.CPUShares = 10000 }, false},
		{"cpu weight too large", func(c *Config) { c.CPUShares = 20000 }, true},
		{"bad network name chars", func(c *Config) { c.NetworkName = "tap 0!" }, true},
		{"network name too long", func(c *Config) { c.NetworkName = "a" + strings.Repeat("b", 128) }, true},
		{"bad protocol", func(c *Config) {
			c.PortMaps = []PortMap{{HostPort: 80, GuestPort: 80, Protocol: "icmp"}}
		}, true},
		{"zero host port", func(c *Config) {
			c.PortMaps = []PortMap{{HostPort: 0, GuestPort: 80, Protocol: ProtocolTCP}}
		}, true},
		{"health check defaults", func(c *Config) {
			c.HealthCheck = &HealthCheckConfig{Type: "tcp", Port: 80}
		}, false},
		{"health check at its bounds", func(c *Config) {
			c.HealthCheck = &HealthCheckConfig{Type: "tcp", Port: 80, Interval: maxHealthInterval, Timeout: maxHealthTimeout, Retries: maxHealthRetries}
		}, false},
		{"health check negative interval", func(c *Config) {
			c.HealthCheck = &HealthCheckConfig{Type: "tcp", Port: 80, Interval: -time.Second}
		}, true},
		{"health check interval too long", func(c *Config) {
			c.HealthCheck = &HealthCheckConfig{Type: "tcp", Port: 80, Interval: maxHealthInterval + 1}
		}, true},
		{"health check negative timeout", func(c *Config) {
			c.HealthCheck = &HealthCheckConfig{Type: "tcp", Port: 80, Timeout: -1}
		}, true},
		{"health check timeout too long", func(c *Config) {
			c.HealthCheck = &HealthCheckConfig{Type: "tcp", Port: 80, Timeout: maxHealthTimeout + 1}
		}, true},
		{"health check negative retries", func(c *Config) {
			c.HealthCheck = &HealthCheckConfig{Type: "tcp", Port: 80, Retries: -1}
		}, true},
		{"health check too many retries", func(c *Config) {
			c.HealthCheck = &HealthCheckConfig{Type: "tcp", Port: 80, Retries: maxHealthRetries + 1}
		}, true},
		{"bad ip", func(c *Config) { c.IPAddress = "999.1.1.1" }, true},
		{"bad gateway", func(c *Config) { c.GatewayIP = "nope" }, true},
		{"bad subnet mask", func(c *Config) { c.SubnetMask = "40" }, true},
		{"empty volume path", func(c *Config) {
			c.Volumes = []VolumeMount{{DiskPath: ""}}
		}, true},
		{"valid env", func(c *Config) { c.Env = []string{"FOO=bar", "PORT=8080"} }, false},
		{"env missing equals", func(c *Config) { c.Env = []string{"FOO"} }, true},
		{"env bad key", func(c *Config) { c.Env = []string{"1BAD=x"} }, true},
		// The environment reaches the guest one KEY=VALUE per line of
		// Spark's env firmware file, which becomes the control channel's
		// CONFIG: a space cannot start another variable, a line break can.
		{"env value with spaces and tabs", func(c *Config) {
			c.Env = []string{"MOTD=hello world", "JAVA_OPTS=-Xmx1g\t-Dx=y", "X=val en1.gateway=10.0.0.66"}
		}, false},
		{"env value with newline", func(c *Config) { c.Env = []string{"X=a\nb"} }, true},
		{"env value with carriage return", func(c *Config) { c.Env = []string{"X=a\rb"} }, true},
		{"env value with NUL", func(c *Config) { c.Env = []string{"X=a\x00b"} }, true},
		{"env value not UTF-8", func(c *Config) { c.Env = []string{"X=a\xffb"} }, true},
		{"valid volume label and path", func(c *Config) {
			c.Volumes = []VolumeMount{{DiskPath: "d.img", Label: "pgdata", GuestPath: "/db"}}
		}, false},
		{"volume label with comma", func(c *Config) {
			c.Volumes = []VolumeMount{{DiskPath: "d.img", Label: "a,b", GuestPath: "/db"}}
		}, false},
		{"volume label with equals", func(c *Config) {
			c.Volumes = []VolumeMount{{DiskPath: "d.img", Label: "a=b", GuestPath: "/db"}}
		}, true},
		{"volume label with colon", func(c *Config) {
			c.Volumes = []VolumeMount{{DiskPath: "d.img", Label: "a:b", GuestPath: "/db"}}
		}, true},
		{"volume label with dot", func(c *Config) {
			c.Volumes = []VolumeMount{{DiskPath: "d.img", Label: "pg-17.12", GuestPath: "/db"}}
		}, false},
		{"volume label with space", func(c *Config) {
			c.Volumes = []VolumeMount{{DiskPath: "d.img", Label: "a b", GuestPath: "/db"}}
		}, true},
		{"volume guest path relative", func(c *Config) {
			c.Volumes = []VolumeMount{{DiskPath: "d.img", Label: "l", GuestPath: "db"}}
		}, true},
		{"volume guest path with space", func(c *Config) {
			c.Volumes = []VolumeMount{{DiskPath: "d.img", Label: "l", GuestPath: "/d b"}}
		}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base
			tt.mutate(&cfg)
			err := validateVMConfig(cfg)
			if tt.wantErr && err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// The error names the variable and says why, never the value.
func TestValidateVMConfig_EnvLineBreakError(t *testing.T) {
	err := validateVMConfig(Config{ImagePath: "img.raw", Memory: "256M", Env: []string{"MOTD=first\nsecond"}})
	if err == nil || !strings.Contains(err.Error(), "MOTD") || !strings.Contains(err.Error(), "line break") || strings.Contains(err.Error(), "first") {
		t.Fatalf("err = %v", err)
	}
}
