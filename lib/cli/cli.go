// Package cli is the thin command entry for the llm-proxy binary.
package cli

import core "github.com/xhd2015/llm-proxy/lib/core"

// Handle dispatches an llm-proxy CLI invocation. The implementation remains in
// lib/core during the lib migration; the public entry lives here.
func Handle(args []string) error { return core.Handle(args) }
