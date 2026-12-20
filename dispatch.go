package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Dispatch is a simulator entry point for the Worker, separate from queue controls.
// Never retry an append whose outcome is unknown.
func dispatch(c command) (string, error) {
	if c.Op != "assign" || !safe.MatchString(c.Attempt) || !safe.MatchString(c.Acquisition) {
		return "", invalid
	}
	switch os.Getenv("BACKEND") {
	case "native":
		return apply(c)
	case "", "nzbget":
	default:
		return "", errors.New("unknown backend")
	}
	url := os.Getenv("NZBGET_URL")
	if !strings.HasPrefix(url, "https://") || os.Getenv("NZBGET_USER") == "" || os.Getenv("NZBGET_PASS") == "" || c.Name == "" || c.Category == "" || c.NZB == "" {
		return "", errors.New("incomplete nzbget configuration")
	}
	if !strings.HasSuffix(c.Name, ".nzb") {
		c.Name += ".nzb"
	}
	if c.Parameters == nil {
		c.Parameters = map[string]string{}
	}
	params := []any{c.Name, base64.StdEncoding.EncodeToString([]byte(c.NZB)), c.Category, c.NZBPriority, c.AddToTop, false, c.Attempt, 0, "score", false, c.Parameters}
	payload, e := json.Marshal(map[string]any{"method": "append", "params": params})
	if e != nil {
		return "", e
	}
	req, e := http.NewRequest("POST", strings.TrimSuffix(url, "/")+"/jsonrpc", bytes.NewReader(payload))
	if e != nil {
		return "", invalid
	}
	req.SetBasicAuth(os.Getenv("NZBGET_USER"), os.Getenv("NZBGET_PASS"))
	req.Header.Set("Content-Type", "application/json")
	r, e := db.Exec("INSERT OR IGNORE INTO legacy VALUES(?,?,'uncertain')", c.Attempt, c.Acquisition)
	if e != nil {
		return "", e
	}
	if n, _ := r.RowsAffected(); n == 0 {
		var previous string
		e = db.QueryRow("SELECT result FROM legacy WHERE attempt=? AND acquisition=?", c.Attempt, c.Acquisition).Scan(&previous)
		return previous, e
	}
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, e := client.Do(req)
	if e != nil {
		return "uncertain", nil
	}
	defer resp.Body.Close()
	var reply struct {
		Result int
		Error  any
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&reply) != nil || reply.Error != nil || reply.Result < 1 {
		return "uncertain", nil
	}
	result := fmt.Sprint(reply.Result)
	_, e = db.Exec("UPDATE legacy SET result=? WHERE attempt=?", result, c.Attempt)
	return result, e
}
