package main

type Box[T any] struct{}

// Read returns a value.
//
// Deprecated: use Value.
// This method remains callable.
func (b *Box[T]) Read() int { return 0 }

func (b Box[T]) main() {}

type Reader interface {
	Read() int
}

// Number represents a count.
type Number int

type (
	// OldNumber is kept for callers.
	//
	// Deprecated: use Number.
	OldNumber = Number
	NewNumber = Number
)

// helper talks about Deprecated: without declaring a deprecated API.
func helper() {}

func first() {} // Deprecated: not the doc comment for the next function.
func next()  {}

func main( /* no arguments */ ) {}
