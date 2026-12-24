package races

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orangeboyChen/race-mcp/internal/testdb"
)

func TestChangeToolReadsHistoryDuringSourceFailure(t *testing.T) {
	db := testdb.Open(t, &snapshot{}, &Change{}, &historyState{})
	change := Change{Name: "Synthetic persisted change", ObservedAt: time.Now()}
	if err := db.Create(&change).Error; err != nil {
		t.Fatal(err)
	}
	s := &Service{Provider: &fakeProvider{fail: true}, DB: db}
	server := NewMCP(s)
	ct, st := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "fixture", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_registration_changes", Arguments: map[string]any{"after_id": 0}})
	if err != nil || result.IsError {
		t.Fatalf("history lost during outage: %+v %v", result, err)
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil || !strings.Contains(string(raw), "Synthetic persisted change") || !strings.Contains(string(raw), "refresh_warning") || !strings.Contains(string(raw), "fixture failure") {
		t.Fatalf("missing history or freshness warning: %s %v", raw, err)
	}
}
