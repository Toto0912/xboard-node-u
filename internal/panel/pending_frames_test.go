package panel

import (
	"encoding/json"
	"testing"
)

func TestAuditPendingShapes(t *testing.T) {
	for _, v := range []struct {
		name, raw string
		want      int
	}{{"integer", "{\"node_id\":7}", 1}, {"numeric-string", "{\"node_id\":\"7\"}", 1}, {"empty-object", "{}", 1}, {"omitted", "", 1}, {"null", "null", 1}, {"negative", `{"node_id":-1}`, 0}, {"fractional", `{"node_id":1.5}`, 0}} {
		count := 0
		last := -1
		w := &WSClient{onEvent: func(e WSEvent) { count++; last = e.NodeID }}
		w.handleDataEvent(wsMessage{Event: WSEventConfigPending, Data: json.RawMessage(v.raw)})
		t.Logf("%s deliveries=%d node=%d", v.name, count, last)
		if count != v.want {
			t.Fatal(v)
		}
	}
}
