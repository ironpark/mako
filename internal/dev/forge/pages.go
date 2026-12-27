package forge

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// maxPages bounds what is read a page at a time: a list's items, a pull
// request's files, as GitHub lists up to 3000 of those.
const maxPages = 30

// readPages reads a list a page at a time, the first numbered 1, to its end or
// to limit items: until a page is empty or the same again, as an API that
// takes no page gives, or until more, told the page's header and how many
// items were read so far, says that none follows. That a page is shorter than
// asked for is no end: how much it holds is the server's to say.
func readPages[S ~[]E, E any](limit int, get func(page int) ([]byte, http.Header, error), more func(hdr http.Header, read int) bool) (S, error) {
	var list S
	var last []byte
	for page := 1; page <= maxPages && len(list) < limit; page++ {
		body, hdr, err := get(page)
		if err != nil {
			return nil, err
		}
		var items S
		if err := json.Unmarshal(body, &items); err != nil {
			return nil, err
		}
		if len(items) == 0 || bytes.Equal(body, last) {
			break
		}
		list, last = append(list, items...), body
		if !more(hdr, len(list)) {
			break
		}
	}
	return list[:min(len(list), limit)], nil
}

// linkHeaderHasNext reads a reply's Link headers: whether there is one, and
// whether it names a next page.
func linkHeaderHasNext(values []string) (present, hasNext bool) {
	for _, raw := range values {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		present = true
		for part := range strings.SplitSeq(raw, ",") {
			_, params, ok := strings.Cut(part, ">")
			if !ok {
				continue
			}
			for param := range strings.SplitSeq(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(k), "rel") {
					continue
				}
				v = strings.Trim(strings.TrimSpace(v), `"`)
				for tok := range strings.FieldsSeq(v) {
					if strings.EqualFold(tok, "next") {
						return true, true
					}
				}
			}
		}
	}
	return present, false
}
