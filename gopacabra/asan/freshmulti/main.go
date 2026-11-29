//go:build gopacabra

// Фікстура P-NEW-02.5: свіжий результат-вказівник серед кількох результатів
// (форма конструктора func NewX() (*X, error) і newRows драйвера sqlite).
// Викликач звільняє об'єкт після останнього читання. Під ASan процес має
// завершитись без звіту; об'єкт, який викликач зберігає чи повертає далі,
// лишається живим. Live rc-local після циклу не росте.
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
	name    [4]byte
}

var (
	errEmpty = errors.New("empty")
	kept     *rows
)

func newRows(n int) (*rows, error) {
	if n == 0 {
		return nil, errEmpty
	}
	return &rows{cols: 3, n: n, name: [4]byte{'r', 'o', 'w', 's'}}, nil
}

// query пересилає свіжий результат далі, як stmt.query.
func query(n int) (*rows, error) {
	r, err := newRows(n)
	if err != nil {
		return nil, err
	}
	return r, nil
}

func count(n int) (int, *rows) {
	r, _ := query(n)
	return n * 2, r
}

func read(n int) int {
	r, err := query(n)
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
		m, r := count(i)
		sum += m - r.n
	}
	if want := 1000*3 + 1000*1001/2 + 1000*1001/2; sum != want {
		println("sum", sum, "want", want)
		os.Exit(3)
	}
	if delta := gopacabraLive(catRCLocal) - before; delta != 0 {
		println("live rc-local delta", delta, "want 0")
		os.Exit(4)
	}
	kept, _ = newRows(7)
	if kept.n != 7 {
		os.Exit(5)
	}
	println("ok", sum)
}
