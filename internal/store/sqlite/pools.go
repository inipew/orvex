package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const (
	defaultReadPoolSize = 4
)

// Pools holds split writer and read-only SQLite connection pools configured
// with per-connection WAL pragmas via the driver DSN.
type Pools struct {
	Writer *sql.DB
	Reader *sql.DB
}

// OpenPools opens a serialized writer pool (MaxOpenConns=1) and a concurrent
// read-only pool (MaxOpenConns=4, query_only=ON on every connection).
func OpenPools(ctx context.Context, path string) (*Pools, error) {
	if path == "" {
		return nil, errors.New("sqlite: database path must not be empty")
	}

	writerDSN := fmt.Sprintf(
		"file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)",
		path,
	)
	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open writer %q: %w", path, err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)
	if err := writer.PingContext(ctx); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("sqlite: ping writer %q: %w", path, err)
	}

	readerDSN := fmt.Sprintf(
		"file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)&_pragma=query_only(ON)",
		path,
	)
	reader, err := sql.Open("sqlite", readerDSN)
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("sqlite: open reader %q: %w", path, err)
	}
	reader.SetMaxOpenConns(defaultReadPoolSize)
	reader.SetMaxIdleConns(defaultReadPoolSize)
	if err := reader.PingContext(ctx); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return nil, fmt.Errorf("sqlite: ping reader %q: %w", path, err)
	}

	return &Pools{
		Writer: writer,
		Reader: reader,
	}, nil
}

// CheckpointPassive runs a non-blocking passive WAL checkpoint on the writer pool.
func (p *Pools) CheckpointPassive(ctx context.Context) error {
	if p == nil || p.Writer == nil {
		return errors.New("sqlite: writer pool is nil")
	}
	_, err := p.Writer.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE);`)
	return err
}

// Close truncates the WAL (best-effort) and closes both reader and writer pools.
func (p *Pools) Close() error {
	if p == nil {
		return nil
	}
	var errs []error
	if p.Reader != nil {
		if err := p.Reader.Close(); err != nil {
			errs = append(errs, fmt.Errorf("sqlite: close reader: %w", err))
		}
	}
	if p.Writer != nil {
		_, _ = p.Writer.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`)
		if err := p.Writer.Close(); err != nil {
			errs = append(errs, fmt.Errorf("sqlite: close writer: %w", err))
		}
	}
	return errors.Join(errs...)
}
