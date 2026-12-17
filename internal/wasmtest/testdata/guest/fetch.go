//go:build fetch

package main

import "encoding/json"

//go:wasmimport parallax fetch
func hostFetch(ptr, length uint32) uint32

//go:wasmimport parallax fetch_read
func hostFetchRead(ptr uint32)

func fetch(url string) string {
	req, _ := json.Marshal(map[string]string{"method": "GET", "url": url})
	n := hostFetch(ptr(req), uint32(len(req)))
	out := make([]byte, n)
	hostFetchRead(ptr(out))
	return string(out)
}
