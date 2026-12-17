//go:build !fetch

package main

func fetch(string) string { panic("fetch is not built in") }
