package order

import (
	"errors"

	"example.com/shop/internal/domain"
	"example.com/shop/internal/pricing"
)

// Sentinel errors of the order lifecycle.
var (
	ErrNotDraft      = errors.New("order is not a draft")
	ErrEmpty         = errors.New("order total is not positive")
	ErrDeclined      = errors.New("payment declined")
	ErrChargeUnknown = errors.New("payment outcome unknown")
)

// Submit places a draft order.
//
//goscope:effects Stock.Reserve, Pay.Charge, Stock.Release, Orders.Save
//goscope:errors ErrNotDraft, ErrEmpty, ErrDeclined, ErrChargeUnknown, Stock.Reserve, Stock.Release, Orders.Save
//goscope:transition Draft -> Placed
func Submit(o domain.Order, stock Stock, pay Pay, orders Orders) (domain.Order, error) {
	if o.State != domain.StateDraft {
		return o, ErrNotDraft
	}
	total := pricing.Price(o)
	if total <= 0 {
		return o, ErrEmpty
	}
	hold, err := stock.Reserve(o.SKU, o.Qty)
	if err != nil {
		return o, err
	}
	status := pay.Charge(o.ID, total)
	switch status {
	case domain.ChargeDone:
	case domain.ChargeRejected:
		releaseErr := stock.Release(hold)
		if releaseErr != nil {
			return o, releaseErr
		}
		return o, ErrDeclined
	case domain.ChargeUnknown:
		return o, ErrChargeUnknown
	}
	placed := pricing.Place(o, total)
	saveErr := orders.Save(placed)
	if saveErr != nil {
		return o, saveErr
	}
	return placed, nil
}

// Cancel withdraws an order that has not been placed.
//
//goscope:transition Draft -> Cancelled
func Cancel(o domain.Order, orders Orders) (domain.Order, error) {
	switch o.State {
	case domain.StateDraft:
		next := o
		next.State = domain.StateCancelled
		err := orders.Save(next)
		if err != nil {
			return o, err
		}
		return next, nil
	case domain.StatePlaced:
		return o, ErrNotDraft
	case domain.StateCancelled:
		return o, nil
	}
	return o, ErrNotDraft
}
