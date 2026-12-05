package download

import (
	"net/http"
	"testing"
	"time"
)

type auditTransport struct{ closed int }

func (t *auditTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, nil }
func (t *auditTransport) CloseIdleConnections()                           { t.closed++ }
func TestAuditTransportClose(t *testing.T) {
	base := &auditTransport{}
	(&http.Client{Transport: base}).CloseIdleConnections()
	before := base.closed
	Client(time.Second, base).CloseIdleConnections()
	t.Logf("direct=%d, wrapper additional callbacks=%d", before, base.closed-before)
	if before != 1 || base.closed != before+1 {
		t.Fatal("close observation differs")
	}
}
