package plugin

import (
	"net/http"
	"strings"
)

// injectEntry is one plugin's registered HTML fragments. head is inserted
// before </head>, body before </body>, in every text/html response.
type injectEntry struct {
	short string
	head  string
	body  string
}

// htmlInjectHandler installs the HTML injection wrapper around the
// application handler. WebSocket upgrades and non-HTML responses pass through
// untouched.
func (m *Manager) htmlInjectHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isUpgradeRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		fragments := m.injectsSnapshot()
		if len(fragments) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		iw := newResponseBuffer(w, maxHTMLInjectBufferBytes, true)
		next.ServeHTTP(iw, r)
		iw.flush(func(header http.Header, body []byte) []byte {
			ct := header.Get("Content-Type")
			if ct == "" {
				ct = http.DetectContentType(body)
				if isHTMLContentType(ct) {
					header.Set("Content-Type", ct)
				}
			}
			if isHTMLContentType(ct) {
				header.Del("Content-Length")
				return injectHTMLContent(body, fragments)
			}
			return body
		})
	})
}

// injectHTMLContent inserts the plugin head/body fragments into an HTML
// document: head before </head>, body before </body> with fallbacks to
// </html> and the document end. Tag matching is case-insensitive.
func injectHTMLContent(body []byte, fragments []*injectEntry) []byte {
	if len(fragments) == 0 {
		return body
	}
	var head, tail strings.Builder
	for _, fragment := range fragments {
		head.WriteString(fragment.head)
		tail.WriteString(fragment.body)
	}
	if head.Len() == 0 && tail.Len() == 0 {
		return body
	}
	text := string(body)
	headHTML, tailHTML := head.String(), tail.String()
	if headHTML != "" {
		if idx := strings.Index(strings.ToLower(text), "</head>"); idx >= 0 {
			text = text[:idx] + headHTML + text[idx:]
		} else {
			text = headHTML + text
		}
	}
	if tailHTML != "" {
		lower := strings.ToLower(text)
		if idx := strings.Index(lower, "</body>"); idx >= 0 {
			text = text[:idx] + tailHTML + text[idx:]
		} else if idx := strings.Index(lower, "</html>"); idx >= 0 {
			text = text[:idx] + tailHTML + text[idx:]
		} else {
			text += tailHTML
		}
	}
	return []byte(text)
}

func isHTMLContentType(ct string) bool {
	return strings.Contains(strings.ToLower(ct), "text/html")
}

func sniffContentType(buffered, next []byte) string {
	const sniffLength = 512
	total := buffered
	if len(total) < sniffLength {
		room := sniffLength - len(total)
		if len(next) > room {
			next = next[:room]
		}
		total = append(append([]byte(nil), total...), next...)
	}
	return http.DetectContentType(total)
}
