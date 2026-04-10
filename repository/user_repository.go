package repository

import (
	"sync"
	"tg/domain"
)

type UserRepository interface {
	GetByChatID(chatID int64) (*domain.User, error)
	Save(user *domain.User) error
}

type InMemoryUserRepository struct {
	mu    sync.RWMutex
	users map[int64]*domain.User
}

func NewInMemoryUserRepository() *InMemoryUserRepository {
	return &InMemoryUserRepository{
		users: make(map[int64]*domain.User),
	}
}

func (r *InMemoryUserRepository) GetByChatID(chatID int64) (*domain.User, error) {
	r.mu.RLock()
	user := r.users[chatID]
	r.mu.RUnlock()
	return user, nil
}

func (r *InMemoryUserRepository) Save(user *domain.User) error {
	r.mu.Lock()
	r.users[user.ChatID] = user
	r.mu.Unlock()
	return nil
}
