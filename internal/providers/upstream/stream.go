package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/bryn-rm/switchyard/internal/domain"
)

// Format is how a provider separates the JSON values of a streamed response.
type Format int

const (
	SSE   Format = iota // Server-sent events.
	Lines               // One JSON value per line.
)

// MaxHeld bounds one upstream event. Adapters that collect a stream to build
// provider data also apply it to the sum of all events, including their framing.
const MaxHeld = 16 << 20

// Stream turns a provider's events into canonical ones. It reads only when
// asked, so a slow client slows the provider instead of filling memory.
type Stream struct {
	// RequestID is the provider's own ID for the request.
	RequestID string

	ctx    context.Context
	cancel context.CancelFunc
	body   io.ReadCloser
	reader *bufio.Reader
	format Format
	max    int

	decode func(data []byte) ([]domain.StreamEvent, error)
	end    func() ([]domain.StreamEvent, error)
	queue  []domain.StreamEvent
	done   bool
	err    error
}

// Open starts a streamed request. Failures before the response body are
// reported as for Post. The caller must call Decode before Next.
func (c *Client) Open(ctx context.Context, url string, in any, format Format) (*Stream, error) {
	ctx, cancel := context.WithCancel(ctx)
	resp, id, err := c.send(ctx, url, in, "text/event-stream, application/x-ndjson")
	if err != nil {
		cancel()
		return nil, err
	}
	return &Stream{RequestID: id, ctx: ctx, cancel: cancel, body: resp.Body, reader: bufio.NewReader(resp.Body), format: format, max: MaxHeld}, nil
}

// Decode sets how one upstream value becomes canonical events. The stream ends
// after the first Finish event. If the provider has no closing value, end
// supplies the last events once the response is complete.
func (s *Stream) Decode(decode func([]byte) ([]domain.StreamEvent, error), end func() ([]domain.StreamEvent, error)) *Stream {
	s.decode, s.end = decode, end
	return s
}

func (s *Stream) Next() (domain.StreamEvent, error) {
	for {
		if len(s.queue) > 0 {
			e := s.queue[0]
			s.queue = s.queue[1:]
			if e.Finish != nil {
				s.queue, s.done = nil, true
			}
			return e, nil
		}
		if s.done {
			return domain.StreamEvent{}, io.EOF
		}
		if s.err != nil {
			return domain.StreamEvent{}, s.err
		}
		data, err := s.read()
		switch {
		case err == nil:
			s.queue, s.err = s.decode(data)
		case err != io.EOF:
			s.err = err
		default:
			// Closed without a closing value unless the adapter can end it.
			s.err = &domain.ProviderError{Kind: domain.Unavailable, Retryable: true, UpstreamID: s.RequestID}
			if s.end != nil {
				if last, err := s.end(); err != nil {
					s.err = err
				} else if len(last) > 0 {
					s.queue = last
				}
			}
		}
	}
}

// Close also disconnects from a provider that is still generating.
func (s *Stream) Close() error {
	s.cancel()
	return s.body.Close()
}

// read returns the next JSON value, valid until the following call. An
// unfinished server-sent event at the end of the response is dropped.
func (s *Stream) read() ([]byte, error) {
	var event []byte
	for {
		line, err := s.line(s.max - len(event))
		if err != nil && (err != io.EOF || len(line) == 0) {
			return nil, err
		}
		if s.format == Lines {
			if len(line) > 0 {
				return line, nil
			}
			continue
		}
		if len(line) == 0 {
			if len(event) > 0 {
				return event, nil
			}
			continue
		}
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if len(event) > 0 {
				event = append(event, '\n')
			}
			event = append(event, bytes.TrimPrefix(data, []byte(" "))...)
		}
	}
}

func (s *Stream) line(limit int) ([]byte, error) {
	var line []byte
	for {
		part, err := s.reader.ReadSlice('\n')
		if len(line)+len(part) > limit {
			return nil, Malformed(s.RequestID)
		}
		line = append(line, part...)
		switch err {
		case nil, io.EOF:
			return bytes.TrimRight(line, "\r\n"), err
		case bufio.ErrBufferFull:
		default:
			return nil, transportError(s.ctx, err, s.RequestID)
		}
	}
}

// Finished converts a decoded response into a stream's last event.
func Finished(r *domain.Response) []domain.StreamEvent {
	c := r.Choices[0]
	return []domain.StreamEvent{{Finish: &domain.Finish{Reason: c.FinishReason, Usage: r.Usage, ProviderData: c.Message.ProviderData}}}
}

// TextEvent returns no event for empty text.
func TextEvent(text string) []domain.StreamEvent {
	if text == "" {
		return nil
	}
	return []domain.StreamEvent{{Text: text}}
}

// CallEvent returns one tool call delta.
func CallEvent(d domain.ToolCallDelta) []domain.StreamEvent {
	return []domain.StreamEvent{{ToolCall: &d}}
}

// Object checks tool arguments for providers that take them as JSON objects.
// Models can leave them empty for a tool without parameters.
func Object(arguments string) (json.RawMessage, error) {
	raw := bytes.TrimSpace([]byte(arguments))
	if len(raw) == 0 {
		return json.RawMessage("{}"), nil
	}
	if raw[0] != '{' || !json.Valid(raw) {
		return nil, domain.ErrToolArguments
	}
	return raw, nil
}

// send makes the request and classifies any status but 200.
func (c *Client) send(ctx context.Context, url string, in any, accept string) (*http.Response, string, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, "", Malformed("")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, "", Malformed("")
	}
	for name, values := range c.Header {
		req.Header[name] = values
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", accept)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", transportError(ctx, err, "")
	}
	id := printable(resp.Header.Get(c.RequestIDHeader))
	if resp.StatusCode == http.StatusOK {
		return resp, id, nil
	}
	defer resp.Body.Close()
	// The status already says what failed, even if its body is cut short.
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	if ctx.Err() != nil {
		return nil, id, ctx.Err()
	}
	return nil, id, c.classify(resp, data, id)
}
