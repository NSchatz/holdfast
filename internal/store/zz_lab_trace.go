package store

// EXPERIMENT ONLY (find-ledger). Never pushed.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"os"
	"sync"
	"time"

	sqlitedrv "modernc.org/sqlite"
)

type LabStmt struct {
	SQL  string
	N    int
	Dur  time.Duration
	Max  time.Duration
	Rows int
	Args []driver.NamedValue
}

var (
	labMu   sync.Mutex
	labStat = map[string]*LabStmt{}
	labSeq  []string
)

// LabFail, when set, is asked before every exec/commit/begin and can refuse it.
var LabFail func(sql string) error

func labNote(q string, d time.Duration, rows int, args []driver.NamedValue) {
	labMu.Lock()
	defer labMu.Unlock()
	s := labStat[q]
	if s == nil {
		s = &LabStmt{SQL: q}
		labStat[q] = s
		labSeq = append(labSeq, q)
	}
	s.N++
	s.Dur += d
	s.Rows += rows
	s.Args = args
	if d > s.Max {
		s.Max = d
	}
}

func LabReset() { labMu.Lock(); labStat = map[string]*LabStmt{}; labSeq = nil; labMu.Unlock() }
func LabStats() []*LabStmt {
	labMu.Lock()
	defer labMu.Unlock()
	var out []*LabStmt
	for _, q := range labSeq {
		out = append(out, labStat[q])
	}
	return out
}

func (s *SQLite) LabDB() *sql.DB { return s.db }

type labDriver struct{ d driver.Driver }

func (l labDriver) Open(name string) (driver.Conn, error) {
	c, err := l.d.Open(name)
	if err != nil {
		return nil, err
	}
	return &labConn{c}, nil
}

type labConn struct{ driver.Conn }

func (c *labConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if LabFail != nil {
		if err := LabFail(q); err != nil {
			return nil, err
		}
	}
	t := time.Now()
	r, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
	labNote(q, time.Since(t), 0, args)
	return r, err
}

func (c *labConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	t := time.Now()
	r, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err != nil {
		labNote(q, time.Since(t), 0, args)
		return nil, err
	}
	return &labRows{Rows: r, q: q, t: t, args: args}, nil
}

func (c *labConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	if LabFail != nil {
		if err := LabFail("BEGIN"); err != nil {
			return nil, err
		}
	}
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
	if err != nil {
		return nil, err
	}
	return labTx{tx}, nil
}

func (c *labConn) ResetSession(ctx context.Context) error {
	return c.Conn.(driver.SessionResetter).ResetSession(ctx)
}
func (c *labConn) IsValid() bool { return c.Conn.(driver.Validator).IsValid() }
func (c *labConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, q)
}

type labTx struct{ driver.Tx }

func (t labTx) Commit() error {
	s := time.Now()
	err := t.Tx.Commit()
	labNote("COMMIT", time.Since(s), 0, nil)
	return err
}

type labRows struct {
	driver.Rows
	q    string
	t    time.Time
	n    int
	done bool
	args []driver.NamedValue
}

func (r *labRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == nil {
		r.n++
	} else if err == io.EOF {
		_ = err
	}
	return err
}
func (r *labRows) Close() error {
	if !r.done {
		r.done = true
		labNote(r.q, time.Since(r.t), r.n, r.args)
	}
	return r.Rows.Close()
}

var labDriverName = "sqlite"

func init() {
	if os.Getenv("HOLDFAST_LAB_TRACE") != "" {
		sql.Register("sqlite-lab", labDriver{&sqlitedrv.Driver{}})
		labDriverName = "sqlite-lab"
	}
}

func labTxLock() string {
	if os.Getenv("HOLDFAST_LAB_TXLOCK") != "" {
		return "&_txlock=immediate"
	}
	return ""
}

// LabQueryOnly makes the ledger refuse every write, as a read-only or full disk does.
func (s *SQLite) LabQueryOnly(on bool) {
	v := "0"
	if on {
		v = "1"
	}
	if _, err := s.db.Exec("PRAGMA query_only=" + v); err != nil {
		panic(err)
	}
}
