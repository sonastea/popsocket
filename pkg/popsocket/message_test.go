package popsocket

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	mock_db "github.com/sonastea/popsocket/internal/mock/db"
)

type failedBatch struct {
	pgx.BatchResults
	err error
}

func (b failedBatch) Close() error { return b.err }

// Real constraint failures and atomicity are covered in PostgreSQL.
func TestMessageStoreSaveError(t *testing.T) {
	wantErr := errors.New("database failure")
	database := mock_db.New(t)
	database.SendBatchFunc = func(context.Context, *pgx.Batch) pgx.BatchResults {
		return failedBatch{err: wantErr}
	}
	saved, err := NewMessageStore(nil, database).Save(t.Context(), saveTestMessage(testConvid("conversation")))
	if saved != nil || !errors.Is(err, wantErr) {
		t.Fatalf("Save = %v, %v; want nil, %v", saved, err, wantErr)
	}
}
