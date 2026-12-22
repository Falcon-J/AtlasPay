package inventory

import (
	"context"
	stderrors "errors"

	"github.com/atlaspay/platform/internal/common/errors"
	"github.com/atlaspay/platform/internal/common/logger"
	"github.com/atlaspay/platform/internal/common/saga"
)

// Service handles inventory business logic
type Service struct {
	repo Store
}

// NewService creates a new inventory service
func NewService(repo Store) *Service {
	return &Service{repo: repo}
}

// GetItem retrieves inventory item by SKU
func (s *Service) GetItem(ctx context.Context, sku string) (*InventoryItem, error) {
	item, err := s.repo.GetBySKU(ctx, sku)
	if err != nil {
		return nil, errors.ErrInternalServer.WithDetails(err.Error())
	}
	if item == nil {
		return nil, errors.ErrNotFound.WithDetails("inventory item not found")
	}
	return item, nil
}

// CheckAvailability checks if items are available
func (s *Service) CheckAvailability(ctx context.Context, items []ReserveItemRequest) (bool, error) {
	for _, reqItem := range items {
		item, err := s.repo.GetBySKU(ctx, reqItem.SKU)
		if err != nil {
			return false, errors.ErrInternalServer.WithDetails(err.Error())
		}
		if item == nil {
			return false, nil
		}
		if item.AvailableQuantity() < reqItem.Quantity {
			return false, nil
		}
	}
	return true, nil
}

// reserveError keeps "no stock" apart from "the database had a problem". The
// first compensates the order; the second is retried.
func reserveError(err error) error {
	var stockErr *StockError
	if stderrors.As(err, &stockErr) {
		return errors.ErrInsufficientStock.WithDetails(stockErr.Error())
	}
	return errors.ErrInternalServer.WithDetails(err.Error())
}

// ReserveStock reserves inventory for an order
func (s *Service) ReserveStock(ctx context.Context, orderID string, sagaItems []saga.OrderItem) error {
	reqItems := make([]ReserveItemRequest, len(sagaItems))
	for i, item := range sagaItems {
		reqItems[i] = ReserveItemRequest{
			SKU:      item.SKU,
			Quantity: item.Quantity,
		}
	}

	_, err := s.repo.ReserveStock(ctx, orderID, reqItems)
	if err != nil {
		logger.Error(ctx).Err(err).Str("order_id", orderID).Msg("failed to reserve stock")
		return reserveError(err)
	}

	logger.Info(ctx).
		Str("order_id", orderID).
		Int("items_count", len(sagaItems)).
		Msg("stock reserved successfully")

	return nil
}

// ReserveStockV2 is for the API handler
func (s *Service) ReserveStockV2(ctx context.Context, req *ReserveRequest) ([]*Reservation, error) {
	reservations, err := s.repo.ReserveStock(ctx, req.OrderID, req.Items)
	if err != nil {
		logger.Error(ctx).Err(err).Str("order_id", req.OrderID).Msg("failed to reserve stock")
		return nil, reserveError(err)
	}

	logger.Info(ctx).
		Str("order_id", req.OrderID).
		Int("items_count", len(reservations)).
		Msg("stock reserved successfully")

	return reservations, nil
}

// ReleaseStock releases reserved inventory (saga compensation)
func (s *Service) ReleaseStock(ctx context.Context, orderID string) error {
	if err := s.repo.ReleaseStock(ctx, orderID); err != nil {
		logger.Error(ctx).Err(err).Str("order_id", orderID).Msg("failed to release stock")
		return errors.ErrInternalServer.WithDetails(err.Error())
	}

	logger.Info(ctx).Str("order_id", orderID).Msg("stock released successfully")
	return nil
}

// CommitStock commits reserved inventory after successful payment
func (s *Service) CommitStock(ctx context.Context, orderID string) error {
	if err := s.repo.CommitStock(ctx, orderID); err != nil {
		logger.Error(ctx).Err(err).Str("order_id", orderID).Msg("failed to commit stock")
		return errors.ErrInternalServer.WithDetails(err.Error())
	}

	logger.Info(ctx).Str("order_id", orderID).Msg("stock committed successfully")
	return nil
}

// GetReservations retrieves reservations for an order
func (s *Service) GetReservations(ctx context.Context, orderID string) ([]*Reservation, error) {
	return s.repo.GetReservationsByOrder(ctx, orderID)
}

// RestockItem adds stock to the inventory
func (s *Service) RestockItem(ctx context.Context, sku string, quantity int) error {
	if err := s.repo.UpdateStock(ctx, sku, quantity); err != nil {
		var stockErr *StockError
		if stderrors.As(err, &stockErr) {
			return errors.ErrNotFound.WithDetails(stockErr.Error())
		}
		logger.Error(ctx).Err(err).Str("sku", sku).Int("quantity", quantity).Msg("failed to restock")
		return errors.ErrInternalServer.WithDetails(err.Error())
	}

	logger.Info(ctx).Str("sku", sku).Int("added_quantity", quantity).Msg("stock successfully replenished")
	return nil
}
