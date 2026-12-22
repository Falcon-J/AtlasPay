//go:build js

// Command simlab is the checkout simulator compiled to WebAssembly for the
// project page. It exposes two functions to JavaScript; both return JSON.
//
//	atlasRun(seed, without)            one schedule
//	atlasSearch(without, from, count)  the shortest failing schedule, if any
package main

import (
	"encoding/json"
	"syscall/js"

	"github.com/atlaspay/platform/internal/common/logger"
	"github.com/atlaspay/platform/internal/sim"
)

func toJSON(v interface{}) interface{} {
	encoded, err := json.Marshal(v)
	if err != nil {
		return js.Null()
	}
	return string(encoded)
}

func main() {
	logger.Discard()
	js.Global().Set("atlasRun", async(func(args []js.Value) interface{} {
		return sim.Run(sim.Options{Seed: int64(args[0].Int()), Without: sim.Safeguard(args[1].String())})
	}))
	js.Global().Set("atlasSearch", async(func(args []js.Value) interface{} {
		ran, failed, shortest := sim.Search(sim.Safeguard(args[0].String()), int64(args[1].Int()), args[2].Int())
		return map[string]interface{}{"ran": ran, "failed": failed, "shortest": shortest}
	}))
	js.Global().Call("atlasReady")
	select {}
}

// async runs fn on its own goroutine and hands the result to the callback in
// the last argument. The scheduler blocks on channels, which must not happen
// on the JavaScript event handler's goroutine.
func async(fn func(args []js.Value) interface{}) js.Func {
	return js.FuncOf(func(_ js.Value, args []js.Value) interface{} {
		done := args[len(args)-1]
		go func() { done.Invoke(toJSON(fn(args))) }()
		return nil
	})
}
