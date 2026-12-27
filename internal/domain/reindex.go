package domain

import "time"

// Order is an order to build anew what the search needs, as the table has it.
type Order struct {
	Kind, Name, By string
	// Number is the time of the order in milliseconds. An index says which number it was built for.
	Number int64
	At     time.Time
	Done   bool
	// Dimension is the length of the vectors of the name, 0 until it is learned.
	Dimension int
	// Items and Characters are what is to be embedded in collections, known when Counted.
	Counted           bool
	Items, Characters int64
	// Held says why it does not go on just now, empty when it does.
	Held string
	// Followed is how many spaces have followed it, FailedSpaces how many of them could not be built.
	Followed, FailedSpaces int
}

// The states of a collection under an order.
const (
	RebuildSwitching = "switching"
	RebuildDone      = "done"
	RebuildFailed    = "failed"
	// RebuildWaiting is built and waits for room in its space.
	RebuildWaiting = "waiting"
)

// Rebuilt is how far one collection is. Owner is the id of the space, File that of its description.
type Rebuilt struct {
	Owner, File string
	// Item names one item of the collection that got no vector, by a sum of its id.
	Item          string
	State, Reason string
	// Base is the version of the description before the switch, First the number of the first new segment.
	// Missing is how many bytes of room a full space lacks.
	Missing int64
	Base    int
	First   uint64
}
