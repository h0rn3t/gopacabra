//go:build gopacabra

// Фікстура P12.5.5.5: свіжий результат-інтерфейс у формі stmt.query і
// conn.query драйвера sqlite. stmt.query пише свіжий *rows в іменований
// результат driver.Rows: тілом, defer-замиканням і замиканням, яке кличуть
// одразу в циклі; попередній об'єкт закриває r.Close() через інтерфейс.
// Викликач читає r.(*rows) і звільняє об'єкт. Під ASan процес має
// завершитись без звіту; live rc-local після циклу на швидкому шляху не росте.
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

type rows struct {
	n      int
	reuse  bool
	closed bool
	name   [4]byte
}

func (r *rows) Close() error {
	r.closed = true
	return nil
}

func (r *rows) Next() bool { return !r.closed }

var (
	errBad    = errors.New("bad")
	errCancel = errors.New("cancel")
)

func newRows(n int) (*rows, error) {
	if n < 0 {
		return nil, errBad
	}
	return &rows{n: n, name: [4]byte{'r', 'o', 'w', 's'}}, nil
}

type stmt struct {
	fast     bool
	canceled bool
	parts    int
}

func (s *stmt) query(n int) (r Rows, err error) {
	defer func() {
		if s.canceled {
			if r != nil {
				r.Close()
			}
			r, err = nil, errCancel
		} else if r == nil && err == nil {
			r, err = newRows(0)
		}
	}()
	if s.fast {
		if r, err = newRows(n); err != nil {
			return nil, err
		}
		r.(*rows).reuse = true
		return r, nil
	}
	for i := 0; i < s.parts; i++ {
		err = func() (err error) {
			if r != nil {
				r.Close()
			}
			if r, err = newRows(n + i); err != nil {
				return err
			}
			return nil
		}()
		if err != nil {
			if r != nil {
				r.Close()
			}
			return nil, err
		}
	}
	return r, nil
}

func (s *stmt) Close() error { return nil }

func connQuery(n int, s *stmt) (r Rows, err error) {
	r, err = s.query(n)
	if err != nil {
		s.Close()
		return nil, err
	}
	if s.fast {
		r.(*rows).reuse = false
	}
	if err := s.Close(); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func read(n int, s *stmt) int {
	r, err := connQuery(n, s)
	if err != nil {
		return -1
	}
	return r.(*rows).n + int(r.(*rows).name[3]-'s')
}

func main() {
	// Шляхи, де об'єкт лишається живим: скасування, помилка, запасний цикл.
	if read(1, &stmt{fast: true, canceled: true}) != -1 {
		os.Exit(2)
	}
	if read(-1, &stmt{fast: true}) != -1 {
		os.Exit(2)
	}
	if got := read(5, &stmt{parts: 3}); got != 7 {
		println("fallback", got, "want 7")
		os.Exit(2)
	}
	if got := read(5, &stmt{}); got != 0 {
		println("empty", got, "want 0")
		os.Exit(2)
	}
	fast := &stmt{fast: true}
	before := gopacabraLive(catRCLocal)
	sum := 0
	for i := 1; i <= 1000; i++ {
		sum += read(i, fast)
	}
	if want := 1000 * 1001 / 2; sum != want {
		println("sum", sum, "want", want)
		os.Exit(3)
	}
	if delta := gopacabraLive(catRCLocal) - before; delta != 0 {
		println("live rc-local delta", delta, "want 0")
		os.Exit(4)
	}
	println("ok", sum)
}
