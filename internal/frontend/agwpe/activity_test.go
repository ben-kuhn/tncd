package agwpe

import (
	"testing"
	"time"
)

// A receive-only client (the Winlink download case) sends no AGWPE data for
// minutes while the bridge feeds it frames. Queuing outbound traffic must
// refresh LastActivity, or the idle sweep closes an active download.
func TestOutboundFrameRefreshesActivity(t *testing.T) {
	c := &client{writeCh: make(chan []byte, 1), lastActivity: time.Now().Add(-time.Hour)}
	before := c.LastActivity()
	c.SendAGWPE(0, 0, 0, "N0CALL", "APRS", nil)
	if !c.LastActivity().After(before) {
		t.Fatal("outbound frame did not refresh LastActivity")
	}
}
