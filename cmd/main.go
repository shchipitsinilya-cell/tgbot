package main

import (
	"tg/config"
	"tg/repository"
	"tg/service"
	"tg/tgadapter"
)

func main() {
	conf, err := config.GetConfig()
	if err != nil {
		panic(err)
	}
	userRepo := repository.NewInMemoryUserRepository()
	botService := service.NewBotService(userRepo, conf.AdminID)

	tgadapter.NewAdapter(conf, botService)

	select {}
}
