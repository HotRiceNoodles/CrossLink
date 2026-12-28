package handler

import (
	"bytes"

	"github.com/crosslink/internal/router"
	"github.com/crosslink/internal/translator"
	"github.com/gin-gonic/gin"
)

// The passthrough relays the upstream's answer as it is, so the model it names
// is the upstream's — the name the mapping serves the request under, which a
// client may never have used and is not meant to see. The translated lane and
// the chat and messages lanes build their answers around the model the client
// asked for. The passthrough's answer now tells the same: every model name it
// carries is replaced by the client's own, the bytes around it left as they
// were (translator.ResponsesAnswerForClient, ResponsesEventForClient).

// responsesClientModelKey holds the model the client asked for, for the
// passthrough's answer to name.
const responsesClientModelKey = "responses_client_model"

// responsesEventForClient gives one passthrough event's payload as the client
// is to receive it. upstreamModel is the model the event's response object
// names, as the relay read it. An event that names no model — every delta — or
// already the client's, is returned as it is; so is everything when the
// request named none (the relay's own tests).
func responsesEventForClient(c *gin.Context, payload []byte, upstreamModel string) []byte {
	clientModel := c.GetString(responsesClientModelKey)
	if clientModel == "" || upstreamModel == "" || upstreamModel == clientModel {
		return payload
	}
	return translator.ResponsesEventForClient(payload, clientModel)
}

// relayResponsesDataLine forwards one data: line of the passthrough relay,
// reading its payload on the way for what the relay must extract, and naming
// the client's model in it where the upstream named another. The line's
// framing — the "data:" prefix, the space after it, the line ending — is the
// upstream's.
func relayResponsesDataLine(c *gin.Context, line []byte, session *router.SessionAffinity, providerName string, peek *responsesStreamPeek) error {
	if payload, ok := responsesSSEPayloadBytes(line); ok {
		if forwarded := noteResponsesDataEvent(c, payload, session, providerName, peek); !bytes.Equal(forwarded, payload) {
			line = responsesLineWithPayload(line, payload, forwarded)
		}
	}
	return relayResponsesLine(c, line)
}

// responsesLineWithPayload is an SSE line with its data: payload replaced and
// everything else as it was.
func responsesLineWithPayload(line, payload, replacement []byte) []byte {
	at := bytes.Index(line, payload)
	if at < 0 {
		return line
	}
	out := make([]byte, 0, len(line)-len(payload)+len(replacement))
	out = append(out, line[:at]...)
	out = append(out, replacement...)
	return append(out, line[at+len(payload):]...)
}
