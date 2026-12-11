package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/inngest/inngestgo"
	"github.com/inngest/inngestgo/object"
	"github.com/inngest/inngestgo/pkg/checkpoint"
	"github.com/inngest/inngestgo/step"
)

func main() {
	c, err := inngestgo.NewClient(inngestgo.ClientOpts{
		AppID: "object-example",
	})
	if err != nil {
		panic(err)
	}

	type S struct {
		Name  string
		Age   int
		State string // "rolling" | "canary" | "healthy"
	}

	type E struct {
		Name  string
		Email string
	}

	f, err := inngestgo.CreateObject(
		c,
		inngestgo.ObjectOpts[S]{
			FunctionOpts: inngestgo.FunctionOpts{
				Checkpoint: checkpoint.ConfigSafe,
				ID:         "object-test",
			},
			Tick: 10 * time.Second,
			Key:  "event.data.name",
			Initial: S{
				Name: "undefined",
				Age:  0,
			},
		},
		inngestgo.EventTrigger("foo", nil),
		func(ctx context.Context, input inngestgo.ObjectInput[E], state *S) error {
			debug("state", state)

			_, err := step.Run(ctx, "load-data", func(context.Context) (any, error) {
				// you can run steps as usual.  just, don't modify
				// state in a step.
				return nil, nil
			})
			if err != nil {
				return err
			}

			// each "bar" event goes into the inbox and starts a run.
			inbox, err := object.Subscribe[E](ctx, "whatever", object.SubscribeOpts{
				Event: "bar",
			})
			if err != nil {
				return err
			}
			events, err := inbox.Batch(ctx)
			if err != nil {
				return err
			}
			debug("inbox", events)

			state.Age += 1
			state.Name = input.Event.Name

			fmt.Println("done")
			fmt.Println("")
			return nil
		},
	)
	if err != nil {
		panic(err)
	}
	_ = f

	fmt.Print("listening on :8080")
	_ = http.ListenAndServe(":8080", c.Serve())
}

func debug(s string, i any) {
	b, _ := json.MarshalIndent(i, "", "  ")
	fmt.Printf("%s: %s\n", s, b)
}
