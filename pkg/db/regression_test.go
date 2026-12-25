package db

import (
	"testing"
	"time"
)

// Without it, an idle connection that silently broke holds up the request.
func TestNewPostgresHasPingTimeout(t *testing.T) {
	database, err := NewPostgres(t.Context(), "postgresql://postgres@localhost:5432/test")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if got := database.(*postgres).pool.Config().PingTimeout; got <= 0 || got > 5*time.Second {
		t.Errorf("PingTimeout = %v, want a few seconds", got)
	}
}
