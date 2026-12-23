// Package order orchestrates the order lifecycle.
package order

import "example.com/shop/internal/domain"

// Stock reserves and releases inventory.
type Stock interface {
	Reserve(sku string, qty int) (domain.Hold, error)
	Release(hold domain.Hold) error
}

// Pay charges the customer; the outcome is three-valued.
type Pay interface {
	Charge(orderID string, amount domain.Money) domain.ChargeStatus
}

// Orders persists order snapshots.
type Orders interface {
	Save(o domain.Order) error
}
