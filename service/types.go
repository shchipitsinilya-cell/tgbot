package service

type ReplyMode int

const (
	ModeSend ReplyMode = iota // отправить новое сообщение
	ModeEdit                  // отредактировать текущее (удобно для inline-кнопок)
)

type Btn struct {
	Text string
	Data string
}

type Menu [][]Btn

type Reply struct {
	Text string
	Menu Menu
	Mode ReplyMode
}
