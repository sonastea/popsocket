package popsocket

import (
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
)

// TestLoadValkeyInitAddress_WithValue tests that the function correctly
// loads a single address from the REDIS_URL environment variable.
func TestLoadValkeyInitAddress_WithValue(t *testing.T) {
	expected := "test.local:6379"
	t.Setenv("REDIS_URL", expected)

	addr := loadValkeyInitAddress()

	if addr[0] != expected {
		t.Fatalf("Addr with value should be `%v`, but got %v", expected, addr)
	}
}

// TestLoadValkeyInitAddress_WithMultipleValues tests that the function handles
// multiple comma-separated addresses and trims spaces around each address.
func TestLoadValkeyInitAddress_WithMultipleValues(t *testing.T) {
	initialAddrs := []string{"redis.local:23456 ", " test.local:23457", " redis2.local:23458 "}
	t.Setenv("REDIS_URL", strings.Join(initialAddrs, ","))

	expected := make([]string, 3)
	for i := range initialAddrs {
		expected[i] = strings.TrimSpace(initialAddrs[i])
	}
	addr := loadValkeyInitAddress()

	if !reflect.DeepEqual(addr, expected) {
		t.Fatalf("Valkey init addresses should be `%v`, but got %v", expected, addr)
	}
}

// TestLoadValkeyInitAddress_WithoutValue tests that the function returns the
// default address when the REDIS_URL environment variable is not set.
func TestLoadValkeyInitAddress_WithoutValue(t *testing.T) {
	os.Unsetenv("REDIS_URL")

	addr := loadValkeyInitAddress()
	expected := "127.0.0.1:6379"

	if addr[0] != expected {
		t.Fatalf("Addr without value should be `%v`, but got %v", expected, addr)
	}
}

// TestNewValkeyClient tests that NewValkeyClient successfully creates
// a ValkeyClient instance when a valid Redis server is available.
func TestNewValkeyClient(t *testing.T) {
	s := miniredis.RunT(t)
	defer s.Close()

	t.Setenv("REDIS_URL", s.Addr())

	_, err := NewValkeyClient()
	if err != nil {
		t.Fatalf("New valkey client failed %v", err)
	}
}

// These don't work later either, and would only be noticed as a missing cache.
func TestNewValkeyClient_ExpectFail(t *testing.T) {
	refuses := miniredis.RunT(t)
	refuses.SetError("NOAUTH Authentication required.")
	for name, addr := range map[string]string{
		"url":             "redis://127.0.0.1:6379",
		"no port":         "127.0.0.1",
		"wrong port":      "127.0.0.1:99999",
		"unknown port":    "127.0.0.1:unknown",
		"refused":         refuses.Addr(),
		"cluster is down": "127.0.0.1:1,127.0.0.1:2",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("REDIS_URL", addr)
			if client, err := NewValkeyClient(); err == nil {
				client.Close()
				t.Error("expected an error")
			}
		})
	}
}

// Nobody else gets what is published until it is there.
func TestValkeyCanBeUnavailableAtFirst(t *testing.T) {
	buf := captureLogger(t, slog.LevelWarn)
	server := miniredis.RunT(t)
	addr := server.Addr()
	for name, tt := range map[string]struct{ stop, start func() }{
		"down": {server.Close, func() {
			if err := server.StartAddr(addr); err != nil {
				t.Fatal(err)
			}
		}},
		"loading": {
			func() { server.SetError("LOADING Valkey is loading the dataset in memory") },
			func() { server.SetError("") },
		},
	} {
		t.Run(name, func(t *testing.T) {
			tt.stop()
			t.Setenv("REDIS_URL", addr)
			cache, err := NewValkeyClient()
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()
			if !strings.Contains(buf.String(), "starting without valkey") {
				t.Errorf("logged %s, want a warning", buf)
			}
			publish := func() error {
				return cache.Do(t.Context(), cache.B().Publish().Channel("c").Message("m").Build()).Error()
			}
			if publish() == nil {
				t.Error("published without valkey")
			}
			tt.start()
			if err := publish(); err != nil {
				t.Errorf("it isn't used once it's available: %v", err)
			}
		})
	}
}
