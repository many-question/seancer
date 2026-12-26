package sqliteutil

import (
	"context"
	"database/sql"
)

// WriteTx uses BEGIN IMMEDIATE. Inside fn use only tx for all SQL. Reentering
// WriteTx would wait on the single writer. Keep slow file/process I/O outside.
func (p *Pool) WriteTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return transact(ctx, p.writer, false, fn)
}

func (p *Pool) ReadTx(ctx context.Context, fn func(*sql.Tx) error) error {
	return transact(ctx, p.reader, true, fn)
}

func transact(ctx context.Context, db *sql.DB, readOnly bool, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback() // also release the connection on panic
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
