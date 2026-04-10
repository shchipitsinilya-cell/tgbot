package service

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"tg/domain"
	"tg/repository"
	"time"
)

type editCtx struct {
	Date string // YYYY-MM-DD
	Time string // HH:MM
}

type bookStep int

const (
	bookStepName  bookStep = 1
	bookStepPhone bookStep = 2
)

type bookCtx struct {
	Date string // YYYY-MM-DD
	Time string // HH:MM
	Step bookStep
}

type BotService struct {
	userRepo repository.UserRepository
	adminID  int64

	// свободные слоты
	mu    sync.RWMutex
	slots map[string]map[string]bool // date -> time(HH:MM) -> free?

	// контекст редактирования слота админом через ввод текста
	editMu  sync.Mutex
	editMap map[int64]editCtx // chatID -> ctx

	// контекст записи пользователя (пока ждём имя/телефон)
	bookMu  sync.Mutex
	bookMap map[int64]bookCtx // chatID -> ctx

	// кэш пользователей (ускоряет ensureUser)
	userMu    sync.RWMutex
	userCache map[int64]*domain.User

	// уведомления админу (задаёт адаптер)
	adminNotify func(adminChatID int64, text string, clientChatID int64)
}

func NewBotService(repo repository.UserRepository, adminID int64) *BotService {
	return &BotService{
		userRepo:    repo,
		adminID:     adminID,
		slots:       make(map[string]map[string]bool), // изначально пусто
		editMap:     make(map[int64]editCtx),
		bookMap:     make(map[int64]bookCtx),
		userCache:   make(map[int64]*domain.User),
		adminNotify: nil,
	}
}

// Устанавливается из адаптера: сервис вызывает это при записи.
func (s *BotService) SetAdminNotifier(fn func(adminChatID int64, text string, clientChatID int64)) {
	s.adminNotify = fn
}

func (s *BotService) HandleStart(chatID int64) Reply {
	user := s.ensureUser(chatID)

	menu := Menu{
		{{Text: "💰 Прайс", Data: "price"}},
		{{Text: "📁 Портфолио", Data: "portfolio"}},
		{{Text: "📅 Расписание", Data: "schedule"}},
	}
	if user.IsAdmin {
		menu = append(menu, []Btn{{Text: "⚙ Панель администратора", Data: "admin"}})
	}

	return Reply{
		Text: "Выберите что вам нужно",
		Menu: menu,
		Mode: ModeSend,
	}
}

func (s *BotService) HandleAction(chatID int64, action string) Reply {
	user := s.ensureUser(chatID)

	// защита админских действий
	if strings.HasPrefix(action, "admin") && !user.IsAdmin {
		return Reply{Text: "Нет доступа", Mode: ModeEdit}
	}

	switch {
	case action == "start":
		r := s.HandleStart(chatID)
		r.Mode = ModeEdit
		return r

	case action == "price":
		return Reply{Text: "💰 Прайс:\nцена", Mode: ModeEdit}

	case action == "portfolio":
		return Reply{Text: "📁 Портфолио...", Mode: ModeEdit}

	// ===== USER: расписание =====
	case action == "schedule":
		if !s.hasAnyFreeSlots() {
			return Reply{
				Text: "Свободного времени на запись нет.",
				Menu: Menu{{{Text: "⬅️ В меню", Data: "start"}}},
				Mode: ModeEdit,
			}
		}

		now := time.Now()
		y, m, ok := s.findNearestMonthWithAvailability(now.Year(), now.Month())
		if !ok {
			return Reply{
				Text: "Свободного времени на запись нет.",
				Menu: Menu{{{Text: "⬅️ В меню", Data: "start"}}},
				Mode: ModeEdit,
			}
		}

		return Reply{
			Text: "Выберите дату для записи:",
			Menu: s.buildScheduleDatesOnlyMenu(y, m),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "schedule:month:"):
		if !s.hasAnyFreeSlots() {
			return Reply{
				Text: "Свободного времени на запись нет.",
				Menu: Menu{{{Text: "⬅️ В меню", Data: "start"}}},
				Mode: ModeEdit,
			}
		}

		ym := strings.TrimPrefix(action, "schedule:month:")
		t, err := time.Parse("2006-01", ym)
		if err != nil {
			return Reply{Text: "Некорректный месяц", Mode: ModeEdit}
		}

		available := s.availableDatesForMonth(t.Year(), t.Month())
		if len(available) == 0 {
			return Reply{
				Text: "В этом месяце свободного времени на запись нет. Переключите месяц:",
				Menu: s.buildScheduleDatesOnlyMenu(t.Year(), t.Month()),
				Mode: ModeEdit,
			}
		}

		return Reply{
			Text: "Выберите дату для записи:",
			Menu: s.buildScheduleDatesOnlyMenu(t.Year(), t.Month()),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "schedule:date:"):
		if !s.hasAnyFreeSlots() {
			return Reply{
				Text: "Свободного времени на запись нет.",
				Menu: Menu{{{Text: "⬅️ В меню", Data: "start"}}},
				Mode: ModeEdit,
			}
		}

		date := strings.TrimPrefix(action, "schedule:date:")
		times := s.GetFreeTimes(date)
		if len(times) == 0 {
			y, m, ok := parseDateYM(date)
			if !ok {
				return Reply{Text: "Некорректная дата", Mode: ModeEdit}
			}
			return Reply{
				Text: "На выбранную дату свободного времени на запись нет. Выберите другую дату:",
				Menu: s.buildScheduleDatesOnlyMenu(y, m),
				Mode: ModeEdit,
			}
		}

		return Reply{
			Text: "Выберите свободное время на " + date + ":",
			Menu: buildTimesMenu("schedule", date, times, "schedule:month:"+date[:7]),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "schedule:time:"):
		date, tm, ok := parseDateTimeAction(action, "schedule:time:")
		if !ok {
			return Reply{Text: "Некорректное время", Mode: ModeEdit}
		}

		// Сначала собираем имя/телефон в 2 шага, затем бронируем слот.
		if strings.TrimSpace(user.Name) == "" {
			s.bookMu.Lock()
			s.bookMap[chatID] = bookCtx{Date: date, Time: tm, Step: bookStepName}
			s.bookMu.Unlock()

			return Reply{
				Text: "Перед записью введите ваше имя (одним сообщением).",
				Menu: Menu{
					{{Text: "⬅️ Назад к выбору времени", Data: "schedule:date:" + date}},
					{{Text: "⬅️ В меню", Data: "start"}},
				},
				Mode: ModeEdit,
			}
		}

		if strings.TrimSpace(user.Phone) == "" {
			s.bookMu.Lock()
			s.bookMap[chatID] = bookCtx{Date: date, Time: tm, Step: bookStepPhone}
			s.bookMu.Unlock()

			return Reply{
				Text: "Теперь введите номер телефона (11 цифр, начинается с 7 или 8). Пример: 79991234567",
				Menu: Menu{
					{{Text: "⬅️ Назад к выбору времени", Data: "schedule:date:" + date}},
					{{Text: "⬅️ В меню", Data: "start"}},
				},
				Mode: ModeEdit,
			}
		}

		r := s.bookSlotAndReply(chatID, date, tm, user)
		r.Mode = ModeEdit
		return r

	// ===== ADMIN: панель =====
	case action == "admin":
		return Reply{
			Text: "⚙ Панель администратора:",
			Menu: Menu{
				{{Text: "➕ Добавить дату и время", Data: "admin:add"}},
				{{Text: "✏️ Изменить дату и время", Data: "admin:edit"}},
				{{Text: "🗑 Удалить дату или время", Data: "admin:delete"}},
				{{Text: "⬅️ Назад", Data: "start"}},
			},
			Mode: ModeEdit,
		}

	// --- ADMIN ADD ---
	case action == "admin:add":
		now := time.Now()
		return Reply{
			Text: "Выберите дату для добавления слота:",
			Menu: s.buildAdminCalendarMenu("admin:add", now.Year(), now.Month(), true),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "admin:add:month:"):
		ym := strings.TrimPrefix(action, "admin:add:month:")
		t, err := time.Parse("2006-01", ym)
		if err != nil {
			return Reply{Text: "Некорректный месяц", Mode: ModeEdit}
		}
		return Reply{
			Text: "Выберите дату для добавления слота:",
			Menu: s.buildAdminCalendarMenu("admin:add", t.Year(), t.Month(), true),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "admin:add:date:"):
		date := strings.TrimPrefix(action, "admin:add:date:")
		times := generateHalfHourTimes("10:00", "19:00")
		return Reply{
			Text: "Выберите время для добавления на " + date + ":",
			Menu: buildTimesMenu("admin:add", date, times, "admin:add:month:"+date[:7]),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "admin:add:time:"):
		date, tm, ok := parseDateTimeAction(action, "admin:add:time:")
		if !ok {
			return Reply{Text: "Некорректное время", Mode: ModeEdit}
		}
		s.AddFreeSlot(date, tm)
		return Reply{
			Text: fmt.Sprintf("Добавлено: %s %s", date, tm),
			Menu: Menu{
				{{Text: "➕ Добавить ещё", Data: "admin:add"}},
				{{Text: "⬅️ В админку", Data: "admin"}},
			},
			Mode: ModeEdit,
		}

	// --- ADMIN DELETE ---
	case action == "admin:delete":
		now := time.Now()
		return Reply{
			Text: "Выберите дату, где есть слоты для удаления:",
			Menu: s.buildAdminCalendarMenu("admin:delete", now.Year(), now.Month(), false),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "admin:delete:month:"):
		ym := strings.TrimPrefix(action, "admin:delete:month:")
		t, err := time.Parse("2006-01", ym)
		if err != nil {
			return Reply{Text: "Некорректный месяц", Mode: ModeEdit}
		}
		return Reply{
			Text: "Выберите дату, где есть слоты для удаления:",
			Menu: s.buildAdminCalendarMenu("admin:delete", t.Year(), t.Month(), false),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "admin:delete:date:"):
		date := strings.TrimPrefix(action, "admin:delete:date:")
		times := s.GetFreeTimes(date)
		if len(times) == 0 {
			y, m, ok := parseDateYM(date)
			if !ok {
				return Reply{Text: "Некорректная дата", Mode: ModeEdit}
			}
			return Reply{
				Text: "На выбранную дату нет слотов. Выберите другую дату:",
				Menu: s.buildAdminCalendarMenu("admin:delete", y, m, false),
				Mode: ModeEdit,
			}
		}
		return Reply{
			Text: "Выберите время для удаления на " + date + ":",
			Menu: buildTimesMenu("admin:delete", date, times, "admin:delete:month:"+date[:7]),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "admin:delete:time:"):
		date, tm, ok := parseDateTimeAction(action, "admin:delete:time:")
		if !ok {
			return Reply{Text: "Некорректное время", Mode: ModeEdit}
		}
		if !s.RemoveFreeSlot(date, tm) {
			return Reply{Text: "Слот не найден (возможно уже удалён).", Mode: ModeEdit}
		}
		return Reply{
			Text: fmt.Sprintf("Удалено: %s %s", date, tm),
			Menu: Menu{
				{{Text: "🗑 Удалить ещё", Data: "admin:delete"}},
				{{Text: "⬅️ В админку", Data: "admin"}},
			},
			Mode: ModeEdit,
		}

	// --- ADMIN EDIT ---
	case action == "admin:edit":
		now := time.Now()
		return Reply{
			Text: "Выберите дату, где есть слот для изменения:",
			Menu: s.buildAdminCalendarMenu("admin:edit", now.Year(), now.Month(), false),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "admin:edit:month:"):
		ym := strings.TrimPrefix(action, "admin:edit:month:")
		t, err := time.Parse("2006-01", ym)
		if err != nil {
			return Reply{Text: "Некорректный месяц", Mode: ModeEdit}
		}
		return Reply{
			Text: "Выберите дату, где есть слот для изменения:",
			Menu: s.buildAdminCalendarMenu("admin:edit", t.Year(), t.Month(), false),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "admin:edit:date:"):
		date := strings.TrimPrefix(action, "admin:edit:date:")
		times := s.GetFreeTimes(date)
		if len(times) == 0 {
			y, m, ok := parseDateYM(date)
			if !ok {
				return Reply{Text: "Некорректная дата", Mode: ModeEdit}
			}
			return Reply{
				Text: "На эту дату нет слотов. Выберите другую дату:",
				Menu: s.buildAdminCalendarMenu("admin:edit", y, m, false),
				Mode: ModeEdit,
			}
		}
		return Reply{
			Text: "Выберите время (которое хотите изменить) на " + date + ":",
			Menu: buildTimesMenu("admin:editpick", date, times, "admin:edit:month:"+date[:7]),
			Mode: ModeEdit,
		}

	case strings.HasPrefix(action, "admin:editpick:time:"):
		date, tm, ok := parseDateTimeAction(action, "admin:editpick:time:")
		if !ok {
			return Reply{Text: "Некорректное время", Mode: ModeEdit}
		}

		s.editMu.Lock()
		s.editMap[chatID] = editCtx{Date: date, Time: tm}
		s.editMu.Unlock()

		return Reply{
			Text: fmt.Sprintf("Слот %s %s выбран.\nТеперь отправьте новое время текстом в формате HH:MM (например 14:30).", date, tm),
			Menu: Menu{{{Text: "⬅️ В админку", Data: "admin"}}},
			Mode: ModeEdit,
		}
	}

	return Reply{Text: "Неизвестная команда", Mode: ModeEdit}
}

func (s *BotService) HandleText(chatID int64, text string) Reply {
	// 1) admin:edit
	s.editMu.Lock()
	ectx, isEdit := s.editMap[chatID]
	if isEdit {
		delete(s.editMap, chatID)
	}
	s.editMu.Unlock()

	if isEdit {
		newTime, ok := parseTimeText(text)
		if !ok {
			s.editMu.Lock()
			s.editMap[chatID] = ectx
			s.editMu.Unlock()

			return Reply{
				Text: "Не понял время. Отправьте в формате HH:MM, например 14:30",
				Mode: ModeSend,
			}
		}

		s.RemoveFreeSlot(ectx.Date, ectx.Time)
		s.AddFreeSlot(ectx.Date, newTime)

		return Reply{
			Text: fmt.Sprintf("Изменено: %s %s -> %s", ectx.Date, ectx.Time, newTime),
			Menu: Menu{{{Text: "⬅️ В админку", Data: "admin"}}},
			Mode: ModeSend,
		}
	}

	// 2) booking: имя/телефон в 2 шага
	s.bookMu.Lock()
	bctx, isBooking := s.bookMap[chatID]
	s.bookMu.Unlock()

	if !isBooking {
		return Reply{}
	}

	u := s.ensureUser(chatID)

	switch bctx.Step {
	case bookStepName:
		name := strings.TrimSpace(text)
		if name == "" {
			return Reply{
				Text: "Имя не должно быть пустым. Введите ваше имя.",
				Mode: ModeSend,
			}
		}

		u.Name = name
		_ = s.userRepo.Save(u)
		s.userMu.Lock()
		s.userCache[chatID] = u
		s.userMu.Unlock()

		// переходим к шагу телефона
		s.bookMu.Lock()
		s.bookMap[chatID] = bookCtx{Date: bctx.Date, Time: bctx.Time, Step: bookStepPhone}
		s.bookMu.Unlock()

		return Reply{
			Text: "Теперь введите номер телефон�� (11 цифр, начинается с 7 или 8). Пример: 79991234567",
			Mode: ModeSend,
		}

	case bookStepPhone:
		phoneDigits := digitsOnly(text)
		if !isValidPhone(phoneDigits) {
			return Reply{
				Text: "Неверный номер. Введите телефон: 11 цифр, начинается с 7 или 8. Пример: 79991234567",
				Mode: ModeSend,
			}
		}

		u.Phone = phoneDigits
		_ = s.userRepo.Save(u)
		s.userMu.Lock()
		s.userCache[chatID] = u
		s.userMu.Unlock()

		// очищаем booking ctx и бронируем
		s.bookMu.Lock()
		delete(s.bookMap, chatID)
		s.bookMu.Unlock()

		r := s.bookSlotAndReply(chatID, bctx.Date, bctx.Time, u)
		r.Mode = ModeSend
		return r

	default:
		// на всякий случай
		s.bookMu.Lock()
		delete(s.bookMap, chatID)
		s.bookMu.Unlock()
		return Reply{}
	}
}

// ====== booking helper ======

func (s *BotService) bookSlotAndReply(clientChatID int64, date, tm string, u *domain.User) Reply {
	if !s.RemoveFreeSlot(date, tm) {
		return Reply{
			Text: "Этот слот уже занят. Выберите другое время:",
			Menu: Menu{
				{{Text: "⬅️ В расписание", Data: "schedule:month:" + date[:7]}},
				{{Text: "⬅️ В меню", Data: "start"}},
			},
			Mode: ModeEdit,
		}
	}

	// текст для админа
	adminText := fmt.Sprintf(
		"Новая запись:\nДата: %s %s\nИмя: %s\nТелефон: %s\nChatID: %d\nСсылка: tg://user?id=%d",
		date, tm, u.Name, u.Phone, clientChatID, clientChatID,
	)
	s.notifyAdminAsync(adminText, clientChatID)

	return Reply{
		Text: fmt.Sprintf("Записал(а) на %s %s.", date, tm),
		Menu: Menu{
			{{Text: "⬅️ В расписание", Data: "schedule:month:" + date[:7]}},
			{{Text: "⬅️ В меню", Data: "start"}},
		},
		Mode: ModeEdit,
	}
}

func (s *BotService) notifyAdminAsync(text string, clientChatID int64) {
	fn := s.adminNotify
	if fn == nil {
		return
	}
	adminID := s.adminID
	go fn(adminID, text, clientChatID)
}

// ====== user/cache ======

func (s *BotService) ensureUser(chatID int64) *domain.User {
	s.userMu.RLock()
	u := s.userCache[chatID]
	s.userMu.RUnlock()
	if u != nil {
		return u
	}

	user, _ := s.userRepo.GetByChatID(chatID)
	if user == nil {
		user = &domain.User{
			ChatID:  chatID,
			IsAdmin: chatID == s.adminID,
		}
		_ = s.userRepo.Save(user)
	} else if chatID == s.adminID && !user.IsAdmin {
		user.IsAdmin = true
		_ = s.userRepo.Save(user)
	}

	s.userMu.Lock()
	s.userCache[chatID] = user
	s.userMu.Unlock()

	return user
}

// ====== slots ======

func (s *BotService) AddFreeSlot(date, tm string) {
	s.mu.Lock()
	if s.slots[date] == nil {
		s.slots[date] = make(map[string]bool)
	}
	s.slots[date][tm] = true
	s.mu.Unlock()
}

func (s *BotService) RemoveFreeSlot(date, tm string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.slots[date]
	if m == nil || !m[tm] {
		return false
	}

	delete(m, tm)
	if len(m) == 0 {
		delete(s.slots, date)
	}
	return true
}

func (s *BotService) GetFreeTimes(date string) []string {
	s.mu.RLock()
	m := s.slots[date]
	if m == nil {
		s.mu.RUnlock()
		return nil
	}

	times := make([]string, 0, len(m))
	for t := range m {
		times = append(times, t)
	}
	s.mu.RUnlock()

	sort.Strings(times)
	return times
}

// ====== calendar helpers ======

func (s *BotService) hasAnyFreeSlots() bool {
	s.mu.RLock()
	ok := len(s.slots) > 0
	s.mu.RUnlock()
	return ok
}

func (s *BotService) availableDatesForMonth(year int, month time.Month) map[string]bool {
	prefix := fmt.Sprintf("%04d-%02d-", year, int(month))
	available := make(map[string]bool)

	s.mu.RLock()
	for date, times := range s.slots {
		if len(times) == 0 {
			continue
		}
		if strings.HasPrefix(date, prefix) {
			available[date] = true
		}
	}
	s.mu.RUnlock()

	return available
}

func (s *BotService) monthHasAvailability(year int, month time.Month) bool {
	prefix := fmt.Sprintf("%04d-%02d-", year, int(month))

	s.mu.RLock()
	for date, times := range s.slots {
		if len(times) == 0 {
			continue
		}
		if strings.HasPrefix(date, prefix) {
			s.mu.RUnlock()
			return true
		}
	}
	s.mu.RUnlock()
	return false
}

func (s *BotService) findNearestMonthWithAvailability(year int, month time.Month) (int, time.Month, bool) {
	if s.monthHasAvailability(year, month) {
		return year, month, true
	}

	base := time.Date(year, month, 1, 0, 0, 0, 0, time.Local)

	for i := 1; i <= 24; i++ {
		t := base.AddDate(0, i, 0)
		if s.monthHasAvailability(t.Year(), t.Month()) {
			return t.Year(), t.Month(), true
		}
	}

	for i := 1; i <= 24; i++ {
		t := base.AddDate(0, -i, 0)
		if s.monthHasAvailability(t.Year(), t.Month()) {
			return t.Year(), t.Month(), true
		}
	}

	return 0, 0, false
}

func (s *BotService) buildScheduleDatesOnlyMenu(year int, month time.Month) Menu {
	available := s.availableDatesForMonth(year, month)

	dates := make([]string, 0, len(available))
	for d := range available {
		dates = append(dates, d)
	}
	sort.Strings(dates)

	cur := time.Date(year, month, 1, 0, 0, 0, 0, time.Local)
	prev := cur.AddDate(0, -1, 0)
	next := cur.AddDate(0, 1, 0)

	title := fmt.Sprintf("%s %d", ruMonth(month), year)

	menu := Menu{
		{
			{Text: "«", Data: "schedule:month:" + prev.Format("2006-01")},
			{Text: title, Data: "noop"},
			{Text: "»", Data: "schedule:month:" + next.Format("2006-01")},
		},
	}

	row := []Btn{}
	for i, ds := range dates {
		label := ds
		if tt, err := time.Parse("2006-01-02", ds); err == nil {
			label = tt.Format("02.01")
		}

		row = append(row, Btn{Text: label, Data: "schedule:date:" + ds})
		if (i+1)%3 == 0 {
			menu = append(menu, row)
			row = []Btn{}
		}
	}
	if len(row) > 0 {
		menu = append(menu, row)
	}

	menu = append(menu, []Btn{{Text: "⬅️ В меню", Data: "start"}})
	return menu
}

func (s *BotService) buildAdminCalendarMenu(prefix string, year int, month time.Month, allowAll bool) Menu {
	if allowAll {
		available := make(map[string]bool)
		days := daysInMonth(year, month)
		for d := 1; d <= days; d++ {
			date := fmt.Sprintf("%04d-%02d-%02d", year, int(month), d)
			available[date] = true
		}
		return buildCalendarMenu(prefix, year, month, available, true)
	}

	available := s.availableDatesForMonth(year, month)
	return buildCalendarMenu(prefix, year, month, available, true)
}

// ====== UI builders ======

func buildTimesMenu(prefix, date string, times []string, backAction string) Menu {
	menu := Menu{}
	row := []Btn{}

	for i, t := range times {
		cbTime := strings.ReplaceAll(t, ":", "-")
		row = append(row, Btn{Text: t, Data: prefix + ":time:" + date + ":" + cbTime})
		if (i+1)%3 == 0 {
			menu = append(menu, row)
			row = []Btn{}
		}
	}
	if len(row) > 0 {
		menu = append(menu, row)
	}

	menu = append(menu, []Btn{{Text: "⬅️ Назад", Data: backAction}})
	return menu
}

func buildCalendarMenu(prefix string, year int, month time.Month, available map[string]bool, showAdminBack bool) Menu {
	cur := time.Date(year, month, 1, 0, 0, 0, 0, time.Local)
	prev := cur.AddDate(0, -1, 0)
	next := cur.AddDate(0, 1, 0)

	title := fmt.Sprintf("%s %d", ruMonth(month), year)

	menu := Menu{
		{
			{Text: "«", Data: prefix + ":month:" + prev.Format("2006-01")},
			{Text: title, Data: "noop"},
			{Text: "»", Data: prefix + ":month:" + next.Format("2006-01")},
		},
		{
			{Text: "Пн", Data: "noop"},
			{Text: "Вт", Data: "noop"},
			{Text: "Ср", Data: "noop"},
			{Text: "Чт", Data: "noop"},
			{Text: "Пт", Data: "noop"},
			{Text: "Сб", Data: "noop"},
			{Text: "Вс", Data: "noop"},
		},
	}

	firstWeekday := int(cur.Weekday())
	if firstWeekday == 0 {
		firstWeekday = 7
	}
	shift := firstWeekday - 1

	days := daysInMonth(year, month)
	row := make([]Btn, 0, 7)

	for i := 0; i < shift; i++ {
		row = append(row, Btn{Text: " ", Data: "noop"})
	}

	for d := 1; d <= days; d++ {
		date := fmt.Sprintf("%04d-%02d-%02d", year, int(month), d)
		text := fmt.Sprintf("%d", d)

		data := "noop"
		if available[date] {
			data = prefix + ":date:" + date
		}
		row = append(row, Btn{Text: text, Data: data})

		if len(row) == 7 {
			menu = append(menu, row)
			row = make([]Btn, 0, 7)
		}
	}

	if len(row) > 0 {
		for len(row) < 7 {
			row = append(row, Btn{Text: " ", Data: "noop"})
		}
		menu = append(menu, row)
	}

	if showAdminBack {
		menu = append(menu, []Btn{{Text: "⬅️ В админку", Data: "admin"}})
	} else {
		menu = append(menu, []Btn{{Text: "⬅️ В меню", Data: "start"}})
	}

	return menu
}

// ====== utils ======

func daysInMonth(year int, month time.Month) int {
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.Local)
	return last.Day()
}

func ruMonth(m time.Month) string {
	names := []string{
		"Январь", "Февраль", "Март", "Апрель", "Май", "Июнь",
		"Июль", "Август", "Сентябрь", "Октябрь", "Ноябрь", "Декабрь",
	}
	return names[int(m)-1]
}

func parseDateTimeAction(action, prefix string) (date string, tm string, ok bool) {
	rest := strings.TrimPrefix(action, prefix)
	parts := strings.Split(rest, ":")
	if len(parts) != 2 {
		return "", "", false
	}
	date = parts[0]
	tm = strings.ReplaceAll(parts[1], "-", ":")
	if len(date) != 10 || len(tm) != 5 {
		return "", "", false
	}
	return date, tm, true
}

func parseTimeText(text string) (string, bool) {
	t := strings.TrimSpace(text)
	t = strings.ReplaceAll(t, ".", ":")
	t = strings.ReplaceAll(t, "-", ":")
	tt, err := time.Parse("15:04", t)
	if err != nil {
		return "", false
	}
	return tt.Format("15:04"), true
}

func parseDateYM(date string) (int, time.Month, bool) {
	if len(date) < 7 {
		return 0, 0, false
	}
	t, err := time.Parse("2006-01", date[:7])
	if err != nil {
		return 0, 0, false
	}
	return t.Year(), t.Month(), true
}

func generateHalfHourTimes(start, end string) []string {
	st, err1 := time.Parse("15:04", start)
	en, err2 := time.Parse("15:04", end)
	if err1 != nil || err2 != nil {
		return []string{"10:00", "10:30", "11:00"}
	}

	out := []string{}
	for t := st; !t.After(en); t = t.Add(30 * time.Minute) {
		out = append(out, t.Format("15:04"))
	}
	return out
}

func digitsOnly(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isValidPhone(d string) bool {
	return len(d) == 11 && (d[0] == '7' || d[0] == '8')
}
