package order

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	ordersv1 "github.com/gulmix/orders/internal/api/orders/v1"
	domain "github.com/gulmix/orders/internal/models/order"
)

// OrderService — интерфейс сервисного слоя для gRPC-контроллера.
type OrderService interface {
	Create(ctx context.Context, customerID string, items []domain.Item) (domain.Order, error)
	CreateWithIdempotency(ctx context.Context, customerID string, items []domain.Item, idempotencyKey string) (domain.Order, bool, error)
	GetByID(ctx context.Context, id string) (domain.Order, error)
	List(ctx context.Context, customerID string, limit int, cursor string) ([]domain.Order, string, error)
	UpdateStatus(ctx context.Context, id, newStatus string) (domain.Order, error)
	Subscribe(orderID string) (<-chan domain.Order, func())
}

// Controller реализует ordersv1.OrderServiceServer.
type Controller struct {
	ordersv1.UnimplementedOrderServiceServer
	service OrderService
}

// NewController создаёт gRPC-контроллер заказов.
func NewController(s OrderService) *Controller {
	return &Controller{service: s}
}

func (c *Controller) CreateOrder(ctx context.Context, req *ordersv1.CreateOrderRequest) (*ordersv1.CreateOrderResponse, error) {
	items := make([]domain.Item, len(req.GetItems()))
	for i, item := range req.GetItems() {
		items[i] = domain.Item{
			SKU:        item.GetSku(),
			Qty:        int(item.GetQty()),
			PriceCents: item.GetPriceCents(),
		}
	}

	ord, _, err := c.service.CreateWithIdempotency(ctx, req.GetCustomerId(), items, req.GetRequestId())
	if err != nil {
		return nil, toGRPCError(err)
	}

	return &ordersv1.CreateOrderResponse{
		Order: toProtoOrder(ord),
	}, nil
}

func (c *Controller) GetOrder(ctx context.Context, req *ordersv1.GetOrderRequest) (*ordersv1.GetOrderResponse, error) {
	if req.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "id cannot be empty")
	}

	ord, err := c.service.GetByID(ctx, req.GetId())
	if err != nil {
		return nil, toGRPCError(err)
	}

	return &ordersv1.GetOrderResponse{
		Order: toProtoOrder(ord),
	}, nil
}

func (c *Controller) ListOrders(ctx context.Context, req *ordersv1.ListOrdersRequest) (*ordersv1.ListOrdersResponse, error) {
	if req.GetPageSize() < 0 {
		return nil, status.Error(codes.InvalidArgument, "page_size must be non-negative")
	}

	orders, nextToken, err := c.service.List(ctx, req.GetCustomerId(), int(req.GetPageSize()), req.GetPageToken())
	if err != nil {
		return nil, toGRPCError(err)
	}

	protoOrders := make([]*ordersv1.Order, len(orders))
	for i, o := range orders {
		protoOrders[i] = toProtoOrder(o)
	}

	return &ordersv1.ListOrdersResponse{
		Orders:        protoOrders,
		NextPageToken: nextToken,
	}, nil
}

func (c *Controller) UpdateOrderStatus(ctx context.Context, req *ordersv1.UpdateOrderStatusRequest) (*ordersv1.UpdateOrderStatusResponse, error) {
	if req.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "id cannot be empty")
	}

	domainStatus, err := fromProtoStatus(req.GetStatus())
	if err != nil {
		return nil, err
	}

	ord, err := c.service.UpdateStatus(ctx, req.GetId(), domainStatus)
	if err != nil {
		return nil, toGRPCError(err)
	}

	return &ordersv1.UpdateOrderStatusResponse{
		Order: toProtoOrder(ord),
	}, nil
}

func (c *Controller) WatchOrder(req *ordersv1.WatchOrderRequest, stream ordersv1.OrderService_WatchOrderServer) error {
	if req.GetId() == "" {
		return status.Error(codes.InvalidArgument, "id cannot be empty")
	}

	current, err := c.service.GetByID(stream.Context(), req.GetId())
	if err != nil {
		return toGRPCError(err)
	}

	if err := stream.Send(&ordersv1.WatchOrderResponse{
		OrderId:   current.ID,
		Status:    toProtoStatus(current.Status),
		ChangedAt: timestamppb.New(current.CreatedAt),
	}); err != nil {
		return err
	}

	if isFinalStatus(current.Status) {
		return nil
	}

	eventCh, unsubscribe := c.service.Subscribe(req.GetId())
	defer unsubscribe()

	ctx := stream.Context()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ord, ok := <-eventCh:
			if !ok {
				return nil
			}

			if err := stream.Send(&ordersv1.WatchOrderResponse{
				OrderId:   ord.ID,
				Status:    toProtoStatus(ord.Status),
				ChangedAt: timestamppb.New(time.Now().UTC()),
			}); err != nil {
				return err
			}

			if isFinalStatus(ord.Status) {
				return nil
			}
		}
	}
}

func isFinalStatus(s string) bool {
	return s == domain.StatusDelivered || s == domain.StatusCancelled
}

func toProtoOrder(o domain.Order) *ordersv1.Order {
	items := make([]*ordersv1.Item, len(o.Items))
	for i, item := range o.Items {
		items[i] = &ordersv1.Item{
			Sku:        item.SKU,
			Qty:        int32(item.Qty),
			PriceCents: item.PriceCents,
		}
	}

	return &ordersv1.Order{
		Id:         o.ID,
		CustomerId: o.CustomerID,
		Status:     toProtoStatus(o.Status),
		Items:      items,
		TotalCents: o.TotalCents,
		CreatedAt:  timestamppb.New(o.CreatedAt),
	}
}

func toProtoStatus(s string) ordersv1.OrderStatus {
	switch s {
	case domain.StatusCreated:
		return ordersv1.OrderStatus_ORDER_STATUS_CREATED
	case domain.StatusPaid:
		return ordersv1.OrderStatus_ORDER_STATUS_PAID
	case domain.StatusShipped:
		return ordersv1.OrderStatus_ORDER_STATUS_SHIPPED
	case domain.StatusDelivered:
		return ordersv1.OrderStatus_ORDER_STATUS_DELIVERED
	case domain.StatusCancelled:
		return ordersv1.OrderStatus_ORDER_STATUS_CANCELLED
	default:
		return ordersv1.OrderStatus_ORDER_STATUS_UNSPECIFIED
	}
}

func fromProtoStatus(s ordersv1.OrderStatus) (string, error) {
	switch s {
	case ordersv1.OrderStatus_ORDER_STATUS_CREATED:
		return domain.StatusCreated, nil
	case ordersv1.OrderStatus_ORDER_STATUS_PAID:
		return domain.StatusPaid, nil
	case ordersv1.OrderStatus_ORDER_STATUS_SHIPPED:
		return domain.StatusShipped, nil
	case ordersv1.OrderStatus_ORDER_STATUS_DELIVERED:
		return domain.StatusDelivered, nil
	case ordersv1.OrderStatus_ORDER_STATUS_CANCELLED:
		return domain.StatusCancelled, nil
	case ordersv1.OrderStatus_ORDER_STATUS_UNSPECIFIED:
		fallthrough
	default:
		return "", status.Error(codes.InvalidArgument, "invalid or unspecified order status")
	}
}

func toGRPCError(err error) error {
	switch {
	case errors.Is(err, domain.ErrUnauthorized):
		return status.Error(codes.Unauthenticated, "unauthorized")
	case errors.Is(err, domain.ErrForbidden):
		return status.Error(codes.PermissionDenied, "access denied")
	case errors.Is(err, domain.ErrNotFound):
		return status.Error(codes.NotFound, "order not found")
	case errors.Is(err, domain.ErrInvalidStatusTransition):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, domain.ErrIdempotencyKeyInUse):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, domain.ErrValidation),
		errors.Is(err, domain.ErrEmptyCustomer),
		errors.Is(err, domain.ErrNoItems),
		errors.Is(err, domain.ErrInvalidQuantity),
		errors.Is(err, domain.ErrInvalidPrice),
		errors.Is(err, domain.ErrInvalidIdempotencyKey),
		errors.Is(err, domain.ErrIdempotencyKeyReused),
		errors.Is(err, domain.ErrInvalidCursor):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		return status.Error(codes.Internal, "internal server error")
	}
}
