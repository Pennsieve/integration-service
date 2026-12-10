package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A failed initialization must not stick: the execution environment is
// reused for later invocations, and caching the error failed every one of
// them (sending their SQS batches to the DLQ) until the environment was
// recycled.
func TestEnsureDB_RetriesAfterAFailedInit(t *testing.T) {
	savedInit, savedPool := initDBFunc, dbPool
	defer func() { initDBFunc, dbPool = savedInit, savedPool }()
	dbPool = nil

	var calls int
	initDBFunc = func(ctx context.Context) error {
		calls++
		if calls == 1 {
			return errors.New("ThrottlingException: Rate exceeded")
		}
		dbPool = &sql.DB{}
		return nil
	}

	require.Error(t, EnsureDB(context.Background()))
	require.NoError(t, EnsureDB(context.Background()), "the second call should try again")
	require.NoError(t, EnsureDB(context.Background()))
	assert.Equal(t, 2, calls, "a successful init is kept")
}
