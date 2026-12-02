package boardrecords

import (
	"strings"

	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
)

var ListColumns = strings.ReplaceAll(PageColumns, "b.page_", "b.list_")

func ListTargets(b *viewstore.BoardRecord) ([]any, func()) {
	var list viewstore.BoardRecord
	targets, finish := PageTargets(&list)
	return targets, func() { finish(); b.ListIssue = list.PageIssue }
}
