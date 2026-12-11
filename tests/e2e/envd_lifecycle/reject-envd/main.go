// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// An intentionally failing envd fixture for AppSnapshot cleanup tests only.
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
)

func main() {
	for _, arg := range os.Args[1:] {
		if arg == "--version" {
			fmt.Println("envd version 0.5.7")
			return
		}
	}
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	http.HandleFunc("/init", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "intentional init rejection", http.StatusBadRequest)
	})
	log.Fatal(http.ListenAndServe(":49983", nil))
}
