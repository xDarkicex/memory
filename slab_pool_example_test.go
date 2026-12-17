package memory_test

import (
	"fmt"

	"github.com/xDarkicex/memory"
)

func ExampleSlabPool() {
	p, err := memory.NewSlabPool(memory.SlabPoolConfig{})
	if err != nil {
		panic(err)
	}
	defer p.Free()
	first, err := p.Allocate(1536)
	if err != nil {
		panic(err)
	}
	second, err := p.AllocatePtr(128)
	if err != nil {
		panic(err)
	}
	*(*uint64)(second) = 42
	if err := p.Deallocate(first); err != nil {
		panic(err)
	}
	p.Trim()
	fmt.Println(*(*uint64)(second), p.Stats().Live)
	if err := p.DeallocatePtr(second); err != nil {
		panic(err)
	}
	// Output: 42 1
}

func ExampleSlabPool_Worker() {
	p, err := memory.NewSlabPool(memory.SlabPoolConfig{})
	if err != nil {
		panic(err)
	}
	defer p.Free()
	w := p.Worker()
	for range 3 {
		b, err := w.Allocate(1024)
		if err != nil {
			panic(err)
		}
		b[0] = 42
		if err := w.Deallocate(b); err != nil {
			panic(err)
		}
	}
	fmt.Println(p.Stats().Live)
	if err := w.Flush(); err != nil {
		panic(err)
	}
	fmt.Println(p.Stats().Live)
	// Output:
	// 1
	// 0
}
