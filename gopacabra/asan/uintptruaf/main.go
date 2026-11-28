//go:build gopacabra

// Програма прийняття P12.4: змінна, чия адреса йде лише в uintptr, лежить на
// стеку. Читання за цією адресою після виходу з функції — помилка й у gc;
// під -asan процес має впасти зі звітом ASan stack-use-after-return.
// Читання йде в горутині: фейковий стек ASan на стеку fiber M:N.
package main

import "unsafe"

func frame() uintptr {
	var x [4]int64
	x[0] = 1
	return uintptr(unsafe.Pointer(&x))
}

func main() {
	done := make(chan bool)
	go func() {
		println(*(*int64)(unsafe.Pointer(frame())))
		done <- true
	}()
	<-done
}
