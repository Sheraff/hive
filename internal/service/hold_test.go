package service

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/wire"
)

func TestHoldBlocksOwnerAndTimerMutations(t *testing.T) {
	w := start(t)
	h := execute.RecoveryHold{Path: filepath.Join(t.TempDir(), "state", "restore.json")}
	w.set(func(s *Server) { s.Hold = h })
	c := client.New(w.socket)
	if err := h.Begin(); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"held", "importing", "damaged"} {
		switch phase {
		case "importing":
			if err := h.Importing(); err != nil {
				t.Fatal(err)
			}
		case "damaged":
			if err := os.WriteFile(h.Path, []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		var observed look.Status
		(&Server{Hold: h}).noteRecovery(&observed)
		want := phase
		if phase == "damaged" {
			want = "unknown"
		}
		if observed.RecoveryPhase != want || len(observed.Notes) != 1 {
			t.Fatalf("recovery phase %s: %+v", phase, observed)
		}
		for _, uid := range []int64{ownerID, rootID} {
			w.caller.Store(uid)
			for _, path := range []string{wire.Apply, wire.Prune, wire.Restart, wire.RestartResult, wire.Shell, wire.UpdateAll, wire.UpdateAllResult, wire.UpdateZone, wire.UpdateZoneResult, wire.Signal, wire.SignalResult, wire.Recovery, wire.UpdateOnly} {
				var reply any
				err := c.JSON(context.Background(), "POST", path, nil, &reply)
				refusal, ok := errors.AsType[*client.Refused](err)
				if !ok || refusal.Status != http.StatusConflict || !strings.Contains(refusal.Message, "Recovery is held") {
					t.Fatalf("%s, UID %d, %s: %v", phase, uid, path, err)
				}
			}
			var status any
			if err := c.JSON(context.Background(), "GET", wire.Version, nil, &status); err != nil {
				t.Fatalf("read-only access failed while %s: %v", phase, err)
			}
		}
	}
	if got := w.zones.commands(); len(got) != 0 {
		t.Errorf("zone touched: %v", got)
	}
}
