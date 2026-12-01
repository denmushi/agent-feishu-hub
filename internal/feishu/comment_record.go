package feishu

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/denmushi/agent-feishu-hub/internal/model"
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func parseRecordLocation(anchor map[string]any) *model.RecordLocation {
	valid := func(value, prefix string) bool {
		return len(value) > len(prefix) && strings.HasPrefix(value, prefix) && idPattern.MatchString(value)
	}
	table := strVal(anchor, "table")
	record := strVal(anchor, "record")
	view := strVal(anchor, "view")
	if !valid(table, "tbl") || !valid(record, "rec") {
		return nil
	}
	if !valid(view, "vew") {
		view = ""
	}
	return &model.RecordLocation{
		TableID:  table,
		RecordID: record,
		ViewID:   view,
	}
}

func buildRecordURL(documentURL string, loc *model.RecordLocation) string {
	if loc == nil {
		return ""
	}
	link, err := url.Parse(documentURL)
	if err != nil || link.Host == "" {
		return ""
	}
	q := link.Query()
	q.Set("table", loc.TableID)
	q.Set("record", loc.RecordID)
	if loc.ViewID != "" {
		q.Set("view", loc.ViewID)
	}
	link.RawQuery = q.Encode()
	return link.String()
}
