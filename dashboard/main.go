package main

import (
	"log"
	_ "time/tzdata"

	"smart-greenhouse/bootstrap"
	"smart-greenhouse/config"
)

func main() {
	app := bootstrap.NewApp()

	port := config.Env("PORT", config.Env("APP_PORT", "3000"))
	log.Fatal(app.Listen(":" + port))
}
