package plexbridge

import (
	"net/http"
	"net/url"
	"novastream/internal/jellyfinbridge/dto"
	"slices"
	"strconv"
	"strings"
	"time"
)

// condition is one filter of a query: genre=12,15 or year>>=2010.
type condition struct {
	field
	op     string
	values []string
}

// conditions reads the filters of a query. The operator is the tail of the
// parameter name: "year>>=2010" arrives as name "year>>" and value "2010".
func (s *Server) conditions(q url.Values) []condition {
	var out []condition
	for name, given := range q {
		key := strings.TrimRight(name, "!<>=")
		op := name[len(key):]
		if i := strings.LastIndexByte(key, '.'); i >= 0 {
			key = key[i+1:]
		}
		f, ok := findField(key)
		if !ok && !slices.Contains(unknownOf, key) {
			continue
		} else if !ok {
			f = field{key: key, kind: "string", values: func(dto.BaseItemDto) []string { return nil }}
		}
		for _, v := range given {
			c := condition{field: f, op: op}
			if rest, ok := strings.CutPrefix(v, "="); ok { // "title==x" not encoded
				c.op, v = op+"=", rest
			}
			for _, part := range strings.Split(v, ",") {
				if f.listed && f.kind == "string" { // a value's number stands for its name
					if n, err := strconv.ParseInt(part, 10, 64); err == nil {
						if k, ok := s.ids.key(n); ok {
							if name, ok := strings.CutPrefix(k, f.key+":"); ok {
								part = name
							}
						}
					}
				}
				if f.kind == "date" {
					part = dateValue(part)
				}
				c.values = append(c.values, strings.ToLower(part))
			}
			out = append(out, c)
		}
	}
	return out
}

// dateValue turns Plex's dates (seconds, 2020-01-31, -30d) into seconds.
func dateValue(v string) string {
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return text(t.Unix())
	}
	units := map[byte]time.Duration{'m': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour, 'o': 30 * 24 * time.Hour, 'y': 365 * 24 * time.Hour}
	if len(v) > 2 && v[0] == '-' {
		tail := v[len(v)-1]
		digits := v[1 : len(v)-1]
		if strings.HasSuffix(v, "mon") {
			tail, digits = 'o', v[1:len(v)-3]
		}
		if n, err := strconv.Atoi(digits); err == nil && units[tail] > 0 {
			return text(time.Now().Add(-time.Duration(n) * units[tail]).Unix())
		}
	}
	return v
}

func (c condition) matches(it dto.BaseItemDto) bool {
	have := c.field.values(it)
	if c.op == "<<" || c.op == ">>" || c.kind != "string" && (c.op == "<" || c.op == ">") {
		if len(have) == 0 || len(c.values) == 0 {
			return false
		}
		a, err1 := strconv.ParseFloat(have[0], 64)
		b, err2 := strconv.ParseFloat(c.values[0], 64)
		if err1 != nil || err2 != nil {
			return false
		}
		switch c.op {
		case "<<":
			return a < b
		case ">>":
			return a > b
		case "<":
			return a <= b
		}
		return a >= b
	}
	hit := false
	for _, h := range have {
		h = strings.ToLower(h)
		for _, v := range c.values {
			switch {
			case c.listed || c.kind != "string" || c.op == "=" || c.op == "!=":
				hit = hit || h == v
			case c.op == "<":
				hit = hit || strings.HasPrefix(h, v)
			case c.op == ">":
				hit = hit || strings.HasSuffix(h, v)
			default:
				hit = hit || strings.Contains(h, v)
			}
		}
	}
	return hit != strings.HasPrefix(c.op, "!")
}

// test decides about one title; nil stands for no condition at all.
type test func(dto.BaseItemDto) bool

func allOf(tests []test) test {
	if len(tests) == 0 {
		return nil
	}
	return func(it dto.BaseItemDto) bool {
		return !slices.ContainsFunc(tests, func(t test) bool { return !t(it) })
	}
}

func anyOf(tests []test) test {
	if len(tests) == 0 {
		return nil
	}
	return func(it dto.BaseItemDto) bool { return slices.ContainsFunc(tests, func(t test) bool { return t(it) }) }
}

// together is the test that all filters of a query make.
func (s *Server) together(q url.Values) test {
	var all []test
	for _, c := range s.conditions(q) {
		all = append(all, c.matches)
	}
	return allOf(all)
}

// expression reads filters that are grouped, which is what the feature
// "queryParser" promises: push=1 and pop=1 are parentheses and or=1 stands
// between alternatives, as in push=1&year=1999&or=1&year=2010&pop=1&genre=5.
// Their order counts, so it takes the parts of the query as they were
// written, and returns those after the group.
func (s *Server) expression(parts []string) (test, []string) {
	var ways, way []test
	next := func() { // ends an alternative
		if t := allOf(way); t != nil {
			ways = append(ways, t)
		}
		way = nil
	}
	for len(parts) > 0 {
		name, value, _ := strings.Cut(parts[0], "=")
		parts = parts[1:]
		name, err1 := url.QueryUnescape(name)
		value, err2 := url.QueryUnescape(value)
		if err1 != nil || err2 != nil {
			continue
		}
		var t test
		switch name {
		case "push":
			t, parts = s.expression(parts)
		case "pop":
			next()
			return anyOf(ways), parts
		case "or":
			next()
		default:
			t = s.together(url.Values{name: {value}})
		}
		if t != nil {
			way = append(way, t)
		}
	}
	next()
	return anyOf(ways), nil
}

// filter applies the filters of a query; asWritten is its text ("": it has no
// groups).
func (s *Server) filter(items []dto.BaseItemDto, q url.Values, asWritten string) []dto.BaseItemDto {
	fits := s.together(q)
	if asWritten != "" && (q.Has("push") || q.Has("or")) {
		fits, _ = s.expression(strings.Split(asWritten, "&"))
	}
	if fits == nil {
		return items
	}
	return slices.DeleteFunc(slices.Clone(items), func(it dto.BaseItemDto) bool { return !fits(it) })
}

// categories are tiles of a library's genres with a picture from each.
func (s *Server) categories(w http.ResponseWriter, r *http.Request, sec section) {
	items, err := s.sectionItems(r, sec, "")
	if err != nil {
		failWith(w, err)
		return
	}
	art := map[string]string{}
	var names []string
	for _, it := range items {
		for _, g := range it.Genres {
			old, known := art[g]
			if !known {
				names = append(names, g)
			}
			if old == "" {
				art[g] = s.metadata(it, view{}).str("art")
			}
		}
	}
	slices.SortFunc(names, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	c := s.secondary(sec, "")
	for _, g := range names {
		d := el("Directory").set("type", "directory").set("key", sec.path()+"/all?genre="+text(s.ids.num("genre:"+strings.ToLower(g)))).set("title", g)
		if art[g] != "" {
			d.set("thumb", "/photo/:/transcode?width=2560&height=1440&url="+url.QueryEscape(art[g]))
		}
		c.add(d)
	}
	reply(w, r, c)
}

func (s *Server) secondary(sec section, title string) *node {
	return container().set("allowSync", false).set("art", "/:/resources/"+sec.kind+"-fanart.jpg").set("content", "secondary").set("identifier", libraryID).
		set("thumb", "/:/resources/"+sec.kind+".png").set("title1", sec.title).opt("title2", title).set("viewGroup", "secondary")
}

func (s *Server) filterNodes(sec section) []*node {
	var out []*node
	for _, f := range fields {
		if f.listed || f.key == "unwatched" && sec.kind == "movie" || f.key == "unwatchedLeaves" && sec.kind == "show" {
			out = append(out, el("Filter").set("filter", f.key).set("filterType", f.kind).set("key", sec.path()+"/"+f.key).set("title", f.title).set("type", "filter"))
		}
	}
	return out
}

func sortNodes(sec section) []*node {
	var out []*node
	for _, o := range orderings {
		d := el("Directory")
		if o.key == "titleSort" {
			d.set("default", "asc")
		}
		d.set("defaultDirection", o.dir).set("descKey", o.key+":desc")
		if o.key == "titleSort" {
			d.set("firstCharacterKey", sec.path()+"/firstCharacter")
		}
		out = append(out, d.set("key", o.key).set("title", o.title))
	}
	return out
}

// handleValues lists what a section can be filtered or sorted by.
func (s *Server) handleValues(w http.ResponseWriter, r *http.Request) {
	sec, ok := s.findSection(w, r)
	if !ok {
		return
	}
	what := pathVar(r, "what")
	switch what {
	case "filters":
		list := s.filterNodes(sec)
		for _, n := range list {
			n.xml, n.json = "Directory", "Directory"
		}
		reply(w, r, s.secondary(sec, "").add(list...))
		return
	case "sorts":
		reply(w, r, s.secondary(sec, "").add(sortNodes(sec)...))
		return
	case "collections", "collection":
		s.handleSectionCollections(w, r)
		return
	case "onDeck":
		s.sectionHub(w, r, sec, "continue")
		return
	case "categories":
		s.categories(w, r, sec)
		return
	case "folder":
		// mediastorm's libraries have no folders to browse: the titles.
		items, err := s.sectionItems(r, sec, "")
		if err != nil {
			failWith(w, err)
			return
		}
		arrange(items, "titleSort")
		s.page(w, r, s.sectionHead(sec, "By Folder"), items, func(dto.BaseItemDto) view { return view{section: sec} })
		return
	}
	f, ok := findField(what)
	if !ok || !f.listed && what != "firstCharacter" {
		reply(w, r, s.secondary(sec, what))
		return
	}
	items, err := s.sectionItems(r, sec, param(r, "type"))
	if err != nil {
		failWith(w, err)
		return
	}
	counts := map[string]int{}
	var names []string
	for _, it := range s.filter(items, r.URL.Query(), r.URL.RawQuery) {
		for _, v := range f.values(it) {
			if counts[v]++; counts[v] == 1 {
				names = append(names, v)
			}
		}
	}
	slices.SortFunc(names, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	if f.kind == "integer" {
		slices.Reverse(names)
	}
	c := s.secondary(sec, "By "+f.title)
	start, size := paging(r)
	total := len(names)
	for _, name := range cut(names, start, size) {
		if what == "firstCharacter" {
			c.add(el("Directory").set("size", counts[name]).set("key", strings.ReplaceAll(name, "#", "%23")).set("title", name))
			continue
		}
		key := name
		if f.kind == "string" && what != "contentRating" {
			key = text(s.ids.num(what + ":" + strings.ToLower(name)))
		} else {
			key = url.QueryEscape(key)
		}
		c.add(el("Directory").set("fastKey", sec.path()+"/all?"+what+"="+key).set("key", key).set("title", name).set("type", what))
	}
	s.pageInfo(w, r, c, total, start)
	reply(w, r, c)
}
