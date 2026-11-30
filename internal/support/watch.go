package support

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"sync"
	"time"
)

// Watch uses one dedicated LISTEN connection per active service (including demo
// pools). Notifications contain no messages and are hints only: sockets also
// compare durable snapshots periodically, so lost notifications cannot lose chat.
type Signal struct {
	Ticket uuid.UUID `json:"ticket"`
	User   uuid.UUID `json:"user"`
	Scope  string    `json:"scope"`
}

func (s *Service) AdmitSocket(user uuid.UUID) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, n := range s.sockets {
		total += n
	}
	if s.sockets[user] >= 4 || total >= 200 {
		return nil, false
	}
	s.sockets[user]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.sockets[user]--
			if s.sockets[user] == 0 {
				delete(s.sockets, user)
			}
		})
	}, true
}
func (s *Service) Typing(ctx context.Context, user, ticket uuid.UUID) error {
	if _, err := s.Access(ctx, user, ticket); err != nil {
		return err
	}
	_, err := s.Pool.Exec(ctx, `SELECT pg_notify('support_typing',json_build_object('ticket',$1::uuid,'user',$2::uuid,'scope',current_schema())::text)`, ticket, user)
	return err
}
func (s *Service) Watch() (<-chan Signal, func()) {
	ch := make(chan Signal, 8)
	s.mu.Lock()
	s.watchers[ch] = struct{}{}
	if s.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		go s.listen(ctx)
	}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.watchers, ch)
		if len(s.watchers) == 0 && s.cancel != nil {
			s.cancel()
			s.cancel = nil
		}
	}
}
func (s *Service) listen(ctx context.Context) {
	for ctx.Err() == nil {
		conn, err := pgx.ConnectConfig(ctx, s.Pool.Config().ConnConfig.Copy())
		var scope string
		if err == nil {
			err = conn.QueryRow(ctx, "SELECT current_schema()").Scan(&scope)
		}
		if err == nil {
			_, err = conn.Exec(ctx, "LISTEN support_changed; LISTEN support_typing")
		}
		if err == nil {
			for ctx.Err() == nil {
				notification, e := conn.WaitForNotification(ctx)
				if e != nil {
					break
				}
				signal := Signal{}
				if notification.Channel == "support_typing" {
					if json.Unmarshal([]byte(notification.Payload), &signal) != nil || signal.Scope != scope {
						continue
					}
				}
				s.mu.Lock()
				for ch := range s.watchers {
					select {
					case ch <- signal:
					default:
					}
				}
				s.mu.Unlock()
			}
		}
		if conn != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = conn.Close(closeCtx)
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
