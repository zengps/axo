package biz

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/objects"
)

func TestChannelSettingsPersistencePreservesOverrideIntent(t *testing.T) {
	for _, cleared := range []bool{false, true} {
		name := "inherit_legacy"
		if cleared {
			name = "explicit_clear"
		}
		t.Run(name, func(t *testing.T) {
			settings := &objects.ChannelSettings{
				OverrideHeaders:    []objects.HeaderEntry{{Key: "User-Agent", Value: "legacy-client"}},
				OverrideParameters: `{"temperature":0.8}`,
				AxoEgress:          &objects.ChannelEgressSettings{Config: objects.ChannelEgressConfig{Persona: "none"}},
			}
			wantHeaders := []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "User-Agent", Value: "legacy-client"}}
			wantBody := []objects.OverrideOperation{{Op: objects.OverrideOpSet, Path: "temperature", Value: "0.8"}}
			if cleared {
				settings.HeaderOverrideOperations = []objects.OverrideOperation{}
				settings.BodyOverrideOperations = []objects.OverrideOperation{}
				wantHeaders = []objects.OverrideOperation{}
				wantBody = []objects.OverrideOperation{}
			}
			data, err := json.Marshal(settings)
			if err != nil {
				t.Fatal(err)
			}
			var persisted objects.ChannelSettings
			if err := json.Unmarshal(data, &persisted); err != nil {
				t.Fatal(err)
			}
			channel := &Channel{Channel: &ent.Channel{Settings: &persisted}}
			if got := channel.GetHeaderOverrideOperations(); !reflect.DeepEqual(got, wantHeaders) {
				t.Fatalf("saved settings changed effective headers: got %#v, want %#v", got, wantHeaders)
			}
			if got := channel.GetBodyOverrideOperations(); !reflect.DeepEqual(got, wantBody) {
				t.Fatalf("saved settings changed effective body operations: got %#v, want %#v", got, wantBody)
			}
		})
	}
}
