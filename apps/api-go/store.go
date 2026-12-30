package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/go-sql-driver/mysql"
)

type M = map[string]any

// sqlRunner also accepts a pinned connection during schema migration.
type sqlRunner interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (c *C) sql() sqlRunner {
	if c.runner != nil {
		return c.runner
	}
	return c.DB
}

func (c *C) query(q string, args ...any) []M {
	rs, err := c.sql().QueryContext(c.Ctx, q, args...)
	must(err)
	defer rs.Close()
	cols, err := rs.ColumnTypes()
	must(err)
	vals := make([]any, len(cols))
	dest := make([]any, len(vals))
	for i := range vals {
		dest[i] = &vals[i]
	}
	rows := []M{}
	for rs.Next() {
		must(rs.Scan(dest...))
		row := make(M, len(cols))
		for i, col := range cols {
			v := vals[i]
			switch x := v.(type) {
			case []byte:
				// Preserve bytes only for binary data. In particular do not convert IDs
				// to float64, even when they exceed the JavaScript safe integer range.
				switch col.DatabaseTypeName() {
				case "BINARY", "VARBINARY", "BLOB", "MEDIUMBLOB", "LONGBLOB", "TINYBLOB", "BIT":
				default:
					v = string(x)
				}
			case uint64:
				if x <= 1<<63-1 {
					v = int64(x)
				} else {
					v = strconv.FormatUint(x, 10)
				}
			}
			row[col.Name()] = v
		}
		rows = append(rows, row)
	}
	must(rs.Err())
	return rows
}

func (c *C) one(q string, args ...any) M {
	rows := c.query(q, args...)
	if len(rows) == 0 {
		return nil
	}
	return rows[0]
}

func (c *C) exec(q string, args ...any) sql.Result {
	r, err := c.sql().ExecContext(c.Ctx, q, args...)
	must(err)
	return r
}

func (c *C) insertUnique(q string, args ...any) bool {
	_, err := c.sql().ExecContext(c.Ctx, q, args...)
	var me *mysql.MySQLError
	if errors.As(err, &me) && me.Number == 1062 {
		return false
	}
	must(err)
	return true
}

func (c *C) tx(fn func(*C)) { c.txLevel(sql.LevelReadCommitted, fn) }

func (c *C) txLevel(level sql.IsolationLevel, fn func(*C)) {
	if _, ok := c.runner.(*sql.Tx); ok {
		fn(c)
		return
	}
	conn, ok := c.sql().(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	})
	if !ok {
		panic("invalid transaction owner")
	}
	tx, err := conn.BeginTx(c.Ctx, &sql.TxOptions{Isolation: level})
	must(err)
	defer tx.Rollback()
	t := *c
	t.runner = tx
	fn(&t)
	must(tx.Commit())
}

func str(v any) string {
	switch n := v.(type) {
	case nil:
		return ""
	case string:
		return n
	case []byte:
		return string(n)
	default:
		return fmt.Sprint(n)
	}
}

func text(v any) string { s, _ := v.(string); return s }

func num(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	case bool:
		if n {
			return 1
		}
		return 0
	}
	i, _ := strconv.ParseInt(str(v), 10, 64)
	return i
}

func date(v any) time.Time {
	if t, ok := v.(time.Time); ok {
		return t.UTC()
	}
	for _, layout := range []string{time.RFC3339Nano, time.DateTime, time.DateOnly} {
		if t, err := time.Parse(layout, str(v)); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func sqlDate(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05.000") }

var shanghai = time.FixedZone("CST", 8*3600)

func weekWindow(t time.Time) (time.Time, time.Time) {
	t = t.In(shanghai)
	d := time.Date(t.Year(), t.Month(), t.Day()-(int(t.Weekday())+6)%7, 0, 0, 0, 0, shanghai).UTC()
	return d, d.AddDate(0, 0, 7)
}
