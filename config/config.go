package config

import (
	"fmt"
	"os"
	"strconv"

	"github.com/joho/godotenv"
)

type BotConfig struct {
	APIKey   string
	Timeout  int
	ProxyURL string
	AdminID  int64
}

func GetConfig() (BotConfig, error) {
	_ = godotenv.Load()

	conf := BotConfig{}

	conf.APIKey = os.Getenv("APIKey")
	if conf.APIKey == "" {
		return conf, fmt.Errorf("API_KEY is required")
	}

	idStr := os.Getenv("AdminID")
	if idStr == "" {
		return conf, fmt.Errorf("AdminID is required")
	}

	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		return conf, fmt.Errorf("invalid BOT_ID: %w", err)
	}
	conf.AdminID = id

	timeoutStr := os.Getenv("Timeout")
	if timeoutStr == "" {
		conf.Timeout = 60
	} else {
		timeout, err := strconv.Atoi(timeoutStr)
		if err != nil {
			return conf, fmt.Errorf("invalid TIMEOUT: %w", err)
		}
		conf.Timeout = timeout
	}

	conf.ProxyURL = os.Getenv("ProxyURL")

	return conf, nil
}
