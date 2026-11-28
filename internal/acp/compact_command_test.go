package acp

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestACPCompactCommandPreservesOperationGates(t *testing.T) {
	for _, scenario := range []string{"insufficient-history", "busy", "transition", "unknown", "cancelled"} {
		t.Run(scenario, func(t *testing.T) {
			factory := parityACPFactory(t)
			created, err := factory.CreateAgentWithOptions(t.Context(), "compact-command", t.TempDir(), "", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			instance := created.(*covoAgentInstance)
			defer instance.Close()
			before := instance.Core().State().Snapshot()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			name := "compact"
			switch scenario {
			case "busy":
				instance.busy.Store(true)
			case "transition":
				release, err := instance.runtime.Current().BeginConfigurationTransition()
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "unknown":
				name = "yolo"
			case "cancelled":
				cancel()
			}
			err = instance.RunCommand(ctx, name, "preserve task context")
			if err == nil {
				t.Fatalf("command bypassed operation gate %q: %v", scenario, err)
			}
			if scenario == "cancelled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("command lost cancellation: %v", err)
			}
			if scenario != "busy" && instance.busy.Load() {
				t.Fatal("command retained adapter busy lease")
			}
			if !reflect.DeepEqual(before, instance.Core().State().Snapshot()) {
				t.Fatal("rejected command changed task history")
			}
		})
	}
}
