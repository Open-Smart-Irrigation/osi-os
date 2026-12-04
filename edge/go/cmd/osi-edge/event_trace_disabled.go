//go:build !eventtrace

package main

import "osi-edge/internal/ingest"

func eventTraceLiveTimers() bool       { return false }
func eventTrace(string, string)        {}
func eventTraceIngest(*ingest.Service) {}
