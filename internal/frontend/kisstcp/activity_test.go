package kisstcp

import (
	"testing"
	"time"
)

// A receive-only client (the Winlink download case) sends no KISS data for
// minutes while the bridge feeds it frames. Queuing outbound traffic must
// refresh LastActivity, or the idle sweep closes an active download.
func TestOutboundFrameRefreshesActivity(t *testing.T) {
	c := &client{writeCh: make(chan []byte, 1), lastActivity: time.Now().Add(-time.Hour)}
	before := c.LastActivity()
	c.enqueue([]byte{0xC0})
	if !c.LastActivity().After(before) {
		t.Fatal("outbound frame did not refresh LastActivity")
	}
}
