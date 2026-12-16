// Command pushadvisor is a test advisor for scripts/validate/push.py: it says nothing when asked, works for
// $DELAY seconds, then speaks about the first added line. With an address argument it serves over HTTP.
package main

import (
	"context"
	"os"
	"strconv"
	"time"

	"github.com/Kizl/twocents/pkg/advisorsdk"
)

func main() {
	delay, _ := strconv.ParseFloat(os.Getenv("DELAY"), 64)
	if delay == 0 {
		delay = 1.5
	}
	a := advisorsdk.Advisor{
		Name:   "talker",
		Events: []string{advisorsdk.FileChanged},
		Review: func(ctx context.Context, ev advisorsdk.Event) ([]advisorsdk.Advice, error) {
			sp := advisorsdk.SpeakerFrom(ctx)
			sp.Working(ev.Session, true)
			go func() {
				defer sp.Working(ev.Session, false)
				time.Sleep(time.Duration(delay * float64(time.Second)))
				sp.Say(ev.Session, advisorsdk.Advice{Rule: "later", Text: "said later, unasked", File: ev.File, Evidence: ev.Added[0].Text})
			}()
			return nil, nil
		},
	}
	if len(os.Args) > 1 {
		if err := a.ListenAndServe(os.Args[1]); err != nil {
			panic(err)
		}
		return
	}
	a.Main()
}
