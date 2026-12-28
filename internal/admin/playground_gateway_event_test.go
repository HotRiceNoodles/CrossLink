package admin

import (
	"bytes"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The console's usage block is the gateway's own frame, written once the
// upstream's stream is over. Under incremental stream inspection the response
// writer is the inspector's relay, which refuses any data after the terminal
// event: sent through it, the block ended every console Responses stream with
// "stream inspection failed". Where the writer offers the gateway-event way
// round the relay, the block takes it; through any other writer it is written
// as before.
type relayLikeWriter struct {
	gin.ResponseWriter
	inspected bytes.Buffer
	gateway   bytes.Buffer
}

func (w *relayLikeWriter) Write(p []byte) (int, error) {
	w.inspected.Write(p)
	return w.ResponseWriter.Write(p)
}

func (w *relayLikeWriter) WriteString(s string) (int, error) {
	w.inspected.WriteString(s)
	return w.ResponseWriter.WriteString(s)
}

func (w *relayLikeWriter) WriteGatewayEvent(s string) (int, error) {
	w.gateway.WriteString(s)
	return w.ResponseWriter.WriteString(s)
}

const usageBlock = "data: {\"type\":\"usage\",\"data\":{\"input\":9,\"output\":5}}\n\n"

func TestPlaygroundWriteUsageEvent_TakesTheGatewayEventWayRoundTheRelay(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	relay := &relayLikeWriter{ResponseWriter: c.Writer}
	c.Writer = relay

	(&PlaygroundHandler{}).writeGatewayEvent(c, usageBlock)

	if relay.inspected.Len() != 0 {
		t.Errorf("the usage block went through the relay: %q", relay.inspected.String())
	}
	if relay.gateway.String() != usageBlock {
		t.Errorf("written as a gateway event = %q, want the block", relay.gateway.String())
	}
	if recorder.Body.String() != usageBlock {
		t.Errorf("the client got %q, want the block", recorder.Body.String())
	}
	if !recorder.Flushed {
		t.Error("the block was not flushed")
	}
}

func TestPlaygroundWriteUsageEvent_WritesThroughAnOrdinaryWriter(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	(&PlaygroundHandler{}).writeGatewayEvent(c, usageBlock)

	if recorder.Body.String() != usageBlock {
		t.Errorf("the client got %q, want the block", recorder.Body.String())
	}
	if !recorder.Flushed {
		t.Error("the block was not flushed")
	}
}
