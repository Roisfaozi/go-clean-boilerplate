package tx_test

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/tx"
	"github.com/jmoiron/sqlx"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSQLXTransactionManager_Commit(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	tm := tx.NewSQLXTransactionManager(sqlxDB, logger)

	mock.ExpectBegin()
	mock.ExpectCommit()

	err = tm.WithinTransaction(context.Background(), func(ctx context.Context) error {
		dbtx, ok := tx.DBTXFromContext(ctx)
		assert.True(t, ok)
		assert.NotNil(t, dbtx)
		return nil
	})

	assert.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXTransactionManager_Rollback(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	tm := tx.NewSQLXTransactionManager(sqlxDB, logger)

	mock.ExpectBegin()
	mock.ExpectRollback()

	expectedErr := errors.New("business logic error")
	err = tm.WithinTransaction(context.Background(), func(ctx context.Context) error {
		dbtx, ok := tx.DBTXFromContext(ctx)
		assert.True(t, ok)
		assert.NotNil(t, dbtx)
		return expectedErr
	})

	assert.ErrorIs(t, err, expectedErr)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXTransactionManager_Panic(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	tm := tx.NewSQLXTransactionManager(sqlxDB, logger)

	mock.ExpectBegin()
	mock.ExpectRollback()

	assert.PanicsWithValue(t, "something went terribly wrong", func() {
		_ = tm.WithinTransaction(context.Background(), func(ctx context.Context) error {
			panic("something went terribly wrong")
		})
	})

	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXTransactionManager_NestedSuccessReusesTransaction(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	tm := tx.NewSQLXTransactionManager(sqlxDB, logger)

	mock.ExpectBegin()
	mock.ExpectCommit()

	var outerDBTX, innerDBTX tx.DBTX
	err = tm.WithinTransaction(context.Background(), func(ctx context.Context) error {
		var ok bool
		outerDBTX, ok = tx.DBTXFromContext(ctx)
		require.True(t, ok)
		require.NotNil(t, outerDBTX)

		return tm.WithinTransaction(ctx, func(nestedCtx context.Context) error {
			var innerOk bool
			innerDBTX, innerOk = tx.DBTXFromContext(nestedCtx)
			require.True(t, innerOk)
			require.NotNil(t, innerDBTX)
			return nil
		})
	})

	assert.NoError(t, err)
	assert.Same(t, outerDBTX, innerDBTX)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXTransactionManager_NestedErrorRollsBackOuter(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	tm := tx.NewSQLXTransactionManager(sqlxDB, logger)

	mock.ExpectBegin()
	mock.ExpectRollback()

	innerErr := errors.New("inner transaction failed")
	err = tm.WithinTransaction(context.Background(), func(ctx context.Context) error {
		return tm.WithinTransaction(ctx, func(nestedCtx context.Context) error {
			return innerErr
		})
	})

	assert.ErrorIs(t, err, innerErr)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestSQLXTransactionManager_NestedPanicRollsBackOuter(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() {
		_ = db.Close()
	}()

	sqlxDB := sqlx.NewDb(db, "sqlmock")
	logger := logrus.New()
	logger.SetOutput(&NoOpWriter{})

	tm := tx.NewSQLXTransactionManager(sqlxDB, logger)

	mock.ExpectBegin()
	mock.ExpectRollback()

	assert.PanicsWithValue(t, "nested panic", func() {
		_ = tm.WithinTransaction(context.Background(), func(ctx context.Context) error {
			return tm.WithinTransaction(ctx, func(nestedCtx context.Context) error {
				panic("nested panic")
			})
		})
	})

	assert.NoError(t, mock.ExpectationsWereMet())
}
