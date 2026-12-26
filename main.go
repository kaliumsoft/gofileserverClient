package main

import (
	"embed"

	"kaliumdrive/client"
)

//go:embed ui/* LICENSE
var web embed.FS

func main() { client.Run(web) }
