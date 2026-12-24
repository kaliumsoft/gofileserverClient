package main

import (
	"embed"

	"gofileserverclient/client"
)

//go:embed ui/*
var web embed.FS

func main() { client.Run(web) }
