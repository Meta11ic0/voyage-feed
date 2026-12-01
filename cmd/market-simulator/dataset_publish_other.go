//go:build !linux

package main

import "fmt"

func pairPublishingSupported() error           { return fmt.Errorf("--out-dir 原子发布仅支持Linux") }
func renamePairNoReplace(string, string) error { return pairPublishingSupported() }
