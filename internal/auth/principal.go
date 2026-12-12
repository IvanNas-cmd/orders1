// Package auth реализует проверку OIDC/JWT-токенов и модель субъекта доступа (Principal).
package auth

import "context"

// Role определяет роль субъекта в системе.
type Role string

const (
	RoleCustomer Role = "customer"
	RoleSupport  Role = "support"
)

// Principal представляет аутентифицированного пользователя из проверенного JWT.
type Principal struct {
	Subject string
	Role    Role
}

type principalKey struct{}

// WithPrincipal кладёт Principal в контекст запроса.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// FromContext извлекает Principal из контекста.
func FromContext(ctx context.Context) (Principal, bool) {
	if ctx == nil {
		return Principal{}, false
	}
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// CanRead проверяет право субъекта прочитать заказ клиента customerID.
func (p Principal) CanRead(customerID string) bool {
	return p.Role == RoleSupport || (p.Role == RoleCustomer && p.Subject != "" && customerID == p.Subject)
}

// CanCreateFor проверяет право субъекта создать заказ на customerID.
func (p Principal) CanCreateFor(customerID string) bool {
	if p.Role == RoleSupport {
		return true
	}
	return p.Role == RoleCustomer && p.Subject != "" && customerID == p.Subject
}

// CanUpdateStatus проверяет право субъекта менять статус заказа.
func (p Principal) CanUpdateStatus() bool {
	return p.Role == RoleSupport
}
