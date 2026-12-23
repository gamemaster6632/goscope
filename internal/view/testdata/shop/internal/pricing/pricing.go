// Package pricing holds pure leaves.
package pricing

import "example.com/shop/internal/domain"

const bulkQty = 10

// Price computes the order total with a bulk discount.
func Price(o domain.Order) domain.Money {
	total := o.Unit * domain.Money(o.Qty)
	if o.Qty >= bulkQty {
		total -= total / 10
	}
	return total
}

// Place returns the placed copy of an order.
func Place(o domain.Order, total domain.Money) domain.Order {
	placed := o
	placed.Total = total
	placed.State = domain.StatePlaced
	return placed
}
