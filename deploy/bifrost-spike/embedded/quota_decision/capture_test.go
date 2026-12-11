package quota_decision

import "sync"

// captured is a payload that a handler of a test server receives and the
// test reads afterwards. The handler runs in another goroutine, so the value
// is published under a lock.
type captured struct {
	mu    sync.Mutex
	value map[string]any
}

// set publishes a payload.
func (c *captured) set(payload map[string]any) {
	c.mu.Lock()
	c.value = payload
	c.mu.Unlock()
}

// get returns the payload that was published last.
func (c *captured) get() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value
}

// capturedText is a text that a handler of a test server receives and the
// test reads afterwards.
type capturedText struct {
	mu    sync.Mutex
	value string
}

// set publishes a text.
func (c *capturedText) set(text string) {
	c.mu.Lock()
	c.value = text
	c.mu.Unlock()
}

// get returns the text that was published last.
func (c *capturedText) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value
}
