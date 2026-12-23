// Package domain holds the immutable value types of the shop.
package domain

// Money is an amount in cents.
type Money int64

// State is the order lifecycle.
type State int

// Order lifecycle states.
const (
	StateDraft State = iota
	StatePlaced
	StateCancelled
)

// ChargeStatus is the three-valued outcome of a payment.
type ChargeStatus int

// Payment outcomes.
const (
	ChargeDone ChargeStatus = iota + 1
	ChargeRejected
	ChargeUnknown
)

// Order is an immutable order snapshot.
type Order struct {
	ID    string
	SKU   string
	Qty   int
	Unit  Money
	Total Money
	State State
}

// Hold identifies reserved stock.
type Hold struct {
	ID string
}
