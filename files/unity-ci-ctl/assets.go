package main

import "embed"

//go:embed all:dist
var embeddedDist embed.FS

//go:embed CIBuild.cs
var embeddedCIBuildCS []byte
