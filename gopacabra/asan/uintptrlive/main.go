//go:build gopacabra

// Програма прийняття P12.4: змінна, чия адреса йде лише в uintptr, лежить на
// стеку і дійсна до виходу з функції — у main і в горутині (стек fiber M:N).
// Під -asan — код 0 без тексту ASan.
package main

import (
	"os"
	"unsafe"
)

func load(p uintptr) int64 {
	return *(*int64)(unsafe.Pointer(p))
}

func frame(i int64) int64 {
	var x [4]int64
	x[3] = i
	return load(uintptr(unsafe.Pointer(&x)) + 24)
}

func main() {
	done := make(chan int64)
	go func() {
		var sum int64
		for i := range int64(100) {
			sum += frame(i)
		}
		done <- sum
	}()
	var sum int64
	for i := range int64(100) {
		sum += frame(i)
	}
	if got := sum + <-done; got != 2*4950 {
		println("sum", got)
		os.Exit(3)
	}
	println("asan-uintptrlive-ok")
}
