package plexbridge

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"strconv"
	"strings"
)

// Plex answers the same data as XML (the default) or JSON. A node is one
// element of either: attributes become XML attributes or JSON fields, and
// children become nested elements or, grouped by name, JSON lists.
type node struct {
	xml, json string // element name and JSON list name (Video and Metadata)
	attrs     []attr
	kids      []*node
	single    bool // JSON: an object, not a list of one
}

type attr struct {
	name  string
	value any
}

// el makes an element with the same name in both formats.
func el(name string) *node { return &node{xml: name, json: name} }

// container is the root of nearly every answer.
func container() *node { return el("MediaContainer") }

// set adds an attribute; values are string, int, int64, float64 or bool.
func (n *node) set(name string, value any) *node {
	for i := range n.attrs {
		if n.attrs[i].name == name {
			n.attrs[i].value = value
			return n
		}
	}
	n.attrs = append(n.attrs, attr{name, value})
	return n
}

// opt adds an attribute unless its value is empty: Plex leaves those out.
func (n *node) opt(name string, value any) *node {
	switch v := value.(type) {
	case string:
		if v == "" {
			return n
		}
	case int:
		if v == 0 {
			return n
		}
	case int64:
		if v == 0 {
			return n
		}
	case float64:
		if v == 0 {
			return n
		}
	case bool:
		if !v {
			return n
		}
	case nil:
		return n
	}
	return n.set(name, value)
}

func (n *node) get(name string) any {
	for _, a := range n.attrs {
		if a.name == name {
			return a.value
		}
	}
	return nil
}

func (n *node) str(name string) string {
	if v := n.get(name); v != nil {
		return attrText(v)
	}
	return ""
}

func (n *node) num(name string) int64 {
	v, _ := strconv.ParseInt(n.str(name), 10, 64)
	return v
}

func (n *node) add(kids ...*node) *node {
	for _, k := range kids {
		if k != nil {
			n.kids = append(n.kids, k)
		}
	}
	return n
}

// all lists the children of one kind, by JSON name.
func (n *node) all(name string) []*node {
	var out []*node
	for _, k := range n.kids {
		if k.json == name {
			out = append(out, k)
		}
	}
	return out
}

func attrText(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		if v {
			return "1"
		}
		return "0"
	}
	return ""
}

func (n *node) writeXML(b *bytes.Buffer) {
	b.WriteByte('<')
	b.WriteString(n.xml)
	for _, a := range n.attrs {
		b.WriteByte(' ')
		b.WriteString(a.name)
		b.WriteString(`="`)
		_ = xml.EscapeText(b, []byte(attrText(a.value)))
		b.WriteByte('"')
	}
	if len(n.kids) == 0 {
		b.WriteString(" />\n")
		return
	}
	b.WriteString(">\n")
	for _, k := range n.kids {
		k.writeXML(b)
	}
	b.WriteString("</" + n.xml + ">\n")
}

func (n *node) writeJSON(b *bytes.Buffer) {
	b.WriteByte('{')
	first := true
	key := func(name string) {
		if !first {
			b.WriteByte(',')
		}
		first = false
		k, _ := json.Marshal(name)
		b.Write(k)
		b.WriteByte(':')
	}
	for _, a := range n.attrs {
		key(a.name)
		v, err := marshalPlain(a.value)
		if err != nil {
			v = []byte("null")
		}
		b.Write(v)
	}
	var order []string
	lists := map[string][]*node{}
	for _, k := range n.kids {
		if lists[k.json] == nil {
			order = append(order, k.json)
		}
		lists[k.json] = append(lists[k.json], k)
	}
	for _, name := range order {
		key(name)
		if list := lists[name]; list[0].single {
			list[0].writeJSON(b)
		} else {
			b.WriteByte('[')
			for i, k := range list {
				if i > 0 {
					b.WriteByte(',')
				}
				k.writeJSON(b)
			}
			b.WriteByte(']')
		}
	}
	b.WriteByte('}')
}

// marshalPlain is json.Marshal without turning &, < and > into escapes.
func marshalPlain(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	err := e.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n"), err
}

// wantsJSON decides the format: XML unless the client prefers JSON.
func wantsJSON(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	if accept == "" {
		accept = r.URL.Query().Get("X-Plex-Accept")
	}
	bestJSON, bestXML := -1.0, -1.0
	for _, part := range strings.Split(accept, ",") {
		fields := strings.Split(part, ";")
		q := 1.0
		for _, f := range fields[1:] {
			if v, ok := strings.CutPrefix(strings.TrimSpace(f), "q="); ok {
				if n, err := strconv.ParseFloat(v, 64); err == nil {
					q = n
				}
			}
		}
		switch strings.ToLower(strings.TrimSpace(fields[0])) {
		case "application/json", "text/json":
			bestJSON = max(bestJSON, q)
		case "application/xml", "text/xml":
			bestXML = max(bestXML, q)
		}
	}
	if bestJSON == bestXML && bestJSON > 0 { // the one named first
		lower := strings.ToLower(accept)
		return strings.Index(lower, "json") < strings.Index(lower, "xml")
	}
	return bestJSON > 0 && bestJSON > bestXML
}

// reply sends a node in the format the client asked for. A MediaContainer
// without a size gets the number of its children.
func reply(w http.ResponseWriter, r *http.Request, n *node) { replyStatus(w, r, http.StatusOK, n) }

func replyStatus(w http.ResponseWriter, r *http.Request, status int, n *node) {
	if n.xml == "MediaContainer" && n.get("size") == nil {
		n.attrs = append([]attr{{"size", len(n.kids)}}, n.attrs...)
	}
	var b bytes.Buffer
	if wantsJSON(r) {
		b.WriteString(`{"` + n.json + `":`)
		n.writeJSON(&b)
		b.WriteByte('}')
		w.Header().Set("Content-Type", "application/json")
	} else {
		b.WriteString(xml.Header)
		n.writeXML(&b)
		w.Header().Set("Content-Type", "text/xml;charset=utf-8")
	}
	w.Header().Set("Content-Length", strconv.Itoa(b.Len()))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(b.Bytes())
	}
}

// fail sends an error the way Plex does: a small HTML page.
func fail(w http.ResponseWriter, status int) {
	text := strconv.Itoa(status) + " " + http.StatusText(status)
	body := "<html><head><title>" + http.StatusText(status) + "</title></head><body><h1>" + text + "</h1></body></html>"
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// done is the empty 200 Plex gives for actions. Apps count 204 as failed.
func done(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusOK)
}

// one makes JSON carry the element as an object instead of a list.
func (n *node) one() *node {
	n.single = true
	return n
}

func (n *node) unset(name string) *node {
	for i := range n.attrs {
		if n.attrs[i].name == name {
			n.attrs = append(n.attrs[:i], n.attrs[i+1:]...)
			break
		}
	}
	return n
}
