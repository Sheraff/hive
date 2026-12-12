package service

import (
	"testing"

	"github.com/Sheraff/hive/internal/wire"
)

func TestRejectUnsupportedSelectors(t *testing.T) {
	w := start(t)
	for _, path := range []string{wire.Update, wire.UpdateResult, wire.Restart, wire.RestartResult, wire.Apply, wire.PreviewApply, wire.Prune} {
		w.dial().send(post(path + "?group=demo")).head(400)
	}
	for _, query := range []string{"scope=group:demo", "group=%zz", "group;x=demo"} {
		w.dial().send(post(wire.Update + "?" + query)).head(400)
	}
	for _, query := range []string{"scope=group:demo", "scope=group:", "scope=group:demo&scope=demo", "scope=group:bad/name", "scope=group:demo&group=demo"} {
		w.dial().send(post(wire.Apply + "?intent=scoped&" + query)).head(400)
	}
	for _, query := range []string{"group=demo", "group=", "group=demo&app=sso", "group=demo&group=other", "group=bad/name"} {
		w.dial().send(get(wire.Status + "?" + query)).head(400)
	}
	if commands := w.zones.commands(); len(commands) != 0 {
		t.Fatalf("refused group selectors ran commands: %v", commands)
	}
}

func TestNoImageUpload(t *testing.T) {
	w := start(t)
	w.dial().send(get("/v1/import?app=sso")).head(404)
	w.dial().send(post("/v1/import?app=sso")).head(404)
	w.dial().send(post("/v1/workshop/install")).head(404)
	if commands := w.zones.commands(); len(commands) != 0 {
		t.Fatalf("unsupported request ran commands: %v", commands)
	}
}
