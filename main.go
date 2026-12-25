package main

import (
	"embed"

	"gofileserverclient/client"
)

//go:embed ui/* LICENSE
var web embed.FS

func main() { client.Run(web) }
