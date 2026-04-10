package domain

type User struct {
	ChatID  int64
	IsAdmin bool

	// Заполняется пользователем один раз (при первой записи)
	Name  string
	Phone string // 11 цифр, начинается с 7 или 8
}
