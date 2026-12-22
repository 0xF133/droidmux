//go:build !unix

package main

import "os"

func sigterm() os.Signal { return os.Interrupt }
