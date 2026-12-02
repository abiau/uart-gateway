package factory

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSSHRemotePortConfig(t *testing.T) {
	for _, tt := range []struct {
		name string
		json string
		port int
	}{
		{"default", `{"ssh":{"enabled":true,"host":"ubuntu","user":"uart-station"}}`, 18081},
		{"override", `{"ssh":{"enabled":true,"host":"ubuntu","user":"uart-station","remote_port":18082}}`, 18082},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(tt.json), 0600); err != nil {
				t.Fatal(err)
			}
			config, err := loadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if config.SSH.RemotePort != tt.port || config.SSH.Port != 22 {
				t.Fatalf("SSH port = %d, remote port = %d; want 22 and %d",
					config.SSH.Port, config.SSH.RemotePort, tt.port)
			}
		})
	}
}
