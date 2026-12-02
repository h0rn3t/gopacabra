//go:build gopacabra

// Фікстура P12.5.5.6: свіжий виклик методу інтерфейсу у формі database/sql
// ctxDriverQuery. conn — єдина реалізація QueryerContext.QueryContext і
// Queryer.Query; обидві повертають свіжий *rows через driver.Rows. Викликач
// ctxDriverQuery і викликач методу напряму читають r.(*rows) і звільняють
// об'єкт. Під ASan процес має завершитись без звіту; live rc-local після
// циклів не росте.
package main

import (
	"errors"
	"os"
	_ "unsafe"
)

//go:linkname gopacabraLive github.com/xgo-dev/llgo/runtime/internal/runtime.Live
func gopacabraLive(cat int32) uint64

const catRCLocal = 1

type Rows interface {
	Close() error
	Next() bool
}

type QueryerContext interface {
	QueryContext(q string) (Rows, error)
}

type Queryer interface {
	Query(q string) (Rows, error)
}

type rows struct {
	n      int
	closed bool
	name   [4]byte
}

func (r *rows) Close() error {
	r.closed = true
	return nil
}

func (r *rows) Next() bool { return !r.closed }

var errBad = errors.New("bad")

func newRows(n int) (*rows, error) {
	if n < 0 {
		return nil, errBad
	}
	return &rows{n: n, name: [4]byte{'r', 'o', 'w', 's'}}, nil
}

type conn struct{ base int }

func (c *conn) query(q string) (Rows, error) {
	r, err := newRows(c.base + len(q))
	if err != nil {
		return nil, err
	}
	return r, nil
}

func (c *conn) QueryContext(q string) (Rows, error) { return c.query(q) }

func (c *conn) Query(q string) (Rows, error) { return c.query(q) }

func ctxDriverQuery(qc QueryerContext, qr Queryer, q string) (Rows, error) {
	if qc != nil {
		return qc.QueryContext(q)
	}
	if q == "" {
		return nil, errBad
	}
	return qr.Query(q)
}

func read(c *conn, viaCtx bool) int {
	var qc QueryerContext
	if viaCtx {
		qc = c
	}
	r, err := ctxDriverQuery(qc, c, "q")
	if err != nil {
		return -1
	}
	return r.(*rows).n + int(r.(*rows).name[3]-'s')
}

func direct(qc QueryerContext) int {
	r, err := qc.QueryContext("")
	if err != nil {
		return -1
	}
	return r.(*rows).n
}

func main() {
	if read(&conn{base: -5}, true) != -1 {
		os.Exit(2)
	}
	before := gopacabraLive(catRCLocal)
	sum := 0
	for i := 1; i <= 1000; i++ {
		c := &conn{base: i - 1}
		sum += read(c, i%2 == 0) + direct(c)
	}
	if want := 1000*1001/2 + 1000*999/2; sum != want {
		println("sum", sum, "want", want)
		os.Exit(3)
	}
	if delta := gopacabraLive(catRCLocal) - before; delta != 0 {
		println("live rc-local delta", delta, "want 0")
		os.Exit(4)
	}
	println("ok", sum)
}
