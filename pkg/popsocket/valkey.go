package popsocket

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"

	"github.com/valkey-io/valkey-go"
)

// loadValkeyInitAddress loads a []string from the REDIS_URL env variable and provides the
// default of []string{"127.0.0.1:6379"} when nothing is set.
func loadValkeyInitAddress() []string {
	addr := os.Getenv("REDIS_URL")
	if addr == "" {
		return []string{"127.0.0.1:6379"}
	}

	addrs := strings.Split(addr, ",")

	for i := range addrs {
		addrs[i] = strings.TrimSpace(addrs[i])
	}

	return addrs
}

// isValkeyAddress is false for an address that never works.
func isValkeyAddress(addr string) bool {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	_, err = net.LookupPort("tcp", port)
	return err == nil
}

// isValkeyUnavailable reports whether connecting can work later. It can't when
// Valkey responds that something is wrong, except when it's still starting.
func isValkeyUnavailable(err error) bool {
	if e, ok := valkey.IsValkeyErr(err); ok {
		return e.IsLoading()
	}
	_, isNetwork := errors.AsType[net.Error](err)
	return isNetwork || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// NewValkeyClient returns an instance of ValkeyClient with the provided options.
// Everything works without the cache, so Valkey doesn't have to be available yet: a
// client for a single address connects when it's used. It can't find out then that
// the address is of a cluster, which needs a restart.
func NewValkeyClient(opts ...valkey.ClientOption) (valkey.Client, error) {
	addr := loadValkeyInitAddress()

	options := valkey.ClientOption{
		InitAddress: addr,
	}

	for _, opt := range opts {
		if opt.DisableCache {
			options.DisableCache = true
		}
	}

	client, err := valkey.NewClient(options)
	if err == nil {
		return client, nil
	}
	if len(addr) > 1 || !isValkeyAddress(addr[0]) || !isValkeyUnavailable(err) {
		return nil, err
	}

	Logger().LogAttrs(context.Background(), slog.LevelWarn, "starting without the cache", ErrorAttr(err))
	// With this it also returns a client when it can't connect.
	options.ForceSingleClient = true
	if client, err = valkey.NewClient(options); client == nil {
		return nil, err
	}
	return client, nil
}
