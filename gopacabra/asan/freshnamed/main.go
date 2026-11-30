//go:build gopacabra

// Фікстура P12.5.5.4: свіжий результат через комірку іменованого
// результату, яку захоплює defer-замикання (форма newRows драйвера sqlite).
// Замикання на шляху помилки кличе r.Close() і пише в комірку nil.
// Викликач звільняє об'єкт після останнього читання. Під ASan процес має
// завершитись без звіту; live rc-local після циклу не росте.
package main

import (
	"errors"
	"os"
	_ "unsafe"
)

//go:linkname gopacabraLive github.com/xgo-dev/llgo/runtime/internal/runtime.Live
func gopacabraLive(cat int32) uint64

const catRCLocal = 1

type rows struct {
	cols, n int
	closed  bool
	name    [4]byte
}

var errEmpty = errors.New("empty")

func (r *rows) Close() error {
	r.closed = true
	return nil
}

func newRows(n int) (r *rows, err error) {
	r = &rows{cols: 3, name: [4]byte{'r', 'o', 'w', 's'}}
	defer func() {
		if err != nil {
			r.Close()
			r = nil
		}
	}()
	if n == 0 {
		return r, errEmpty // замикання закриває r і пише в комірку nil
	}
	r.n = n
	return r, nil
}

func read(n int) int {
	r, err := newRows(n)
	if err != nil {
		return -1
	}
	return r.cols + r.n + int(r.name[3]-'s')
}

func main() {
	if read(0) != -1 {
		os.Exit(2)
	}
	before := gopacabraLive(catRCLocal)
	sum := 0
	for i := 1; i <= 1000; i++ {
		sum += read(i)
	}
	if want := 1000*3 + 1000*1001/2; sum != want {
		println("sum", sum, "want", want)
		os.Exit(3)
	}
	if delta := gopacabraLive(catRCLocal) - before; delta != 0 {
		println("live rc-local delta", delta, "want 0")
		os.Exit(4)
	}
	println("ok", sum)
}
