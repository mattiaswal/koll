package device

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/mattiaswal/koll/internal/restconf"
)

// A YANG container is one of two kinds. A plain one only groups what is
// in it, and an empty one says nothing. A presence container is a
// setting by existing: an empty ietf-ip:ipv6 on an interface turns IPv6
// on with all its defaults. Which kind a container is cannot be seen in
// the data, only in the model, so the models are read from the device.

// schemas keeps what has been learned, by the content-id of the YANG
// library. Devices with the same software share an entry, and the
// models are fetched once.
var schemas sync.Map // content-id -> *schema

type schema struct {
	once     sync.Once
	presence map[string]bool // names of presence containers, nil if unknown
	// failed is when fetching the models did not work, zero when it did.
	failed time.Time
}

// presenceContainers returns the names of the presence containers in
// the models of a device, or nil when the device does not hand its
// models out. The names are without module, so a plain container that
// shares its name with a presence container somewhere else is taken
// for one. That errs on the side of reporting a difference.
func presenceContainers(ctx context.Context, c *restconf.Client) map[string]bool {
	var lib struct {
		Library struct {
			ContentID string `json:"content-id"`
			ModuleSet []struct {
				Module     []yangFile `json:"module"`
				ImportOnly []yangFile `json:"import-only-module"`
			} `json:"module-set"`
		} `json:"ietf-yang-library:yang-library"`
	}
	if c.GetOper(ctx, "ietf-yang-library:yang-library", &lib) != nil || lib.Library.ContentID == "" {
		return nil
	}
	entry, _ := schemas.LoadOrStore(lib.Library.ContentID, &schema{})
	s := entry.(*schema)
	s.once.Do(func() {
		var files []string
		for _, ms := range lib.Library.ModuleSet {
			for _, m := range append(ms.Module, ms.ImportOnly...) {
				files = append(files, m.file())
				for _, sub := range m.Submodule {
					files = append(files, sub.file())
				}
			}
		}
		names := map[string]bool{}
		var mu sync.Mutex
		var wg sync.WaitGroup
		fetched := 0
		slots := make(chan struct{}, 8)
		for _, f := range files {
			wg.Add(1)
			go func() {
				defer wg.Done()
				slots <- struct{}{}
				defer func() { <-slots }()
				// RFC 8040 does not say where models are served.
				// This is where Infix has them.
				text, err := c.Fetch(ctx, "/yang/"+f)
				if err != nil {
					return
				}
				found := presenceNames(string(text))
				mu.Lock()
				fetched++
				for _, n := range found {
					names[n] = true
				}
				mu.Unlock()
			}()
		}
		wg.Wait()
		// With only some of the models, a presence container could
		// be missed, so it has to be all of them.
		if fetched == len(files) && fetched > 0 {
			s.presence = names
		} else {
			s.failed = time.Now()
		}
	})
	// A failure is remembered for a while, and then tried again. Every
	// read of the device would else ask for every model again, several
	// hundred requests to a device that has just shown it is slow or
	// does not serve them. Only this entry is dropped, not a newer one
	// that another read has put in its place.
	if s.presence == nil && time.Since(s.failed) > schemaRetry {
		schemas.CompareAndDelete(lib.Library.ContentID, s)
	}
	return s.presence
}

// schemaRetry is how long a device is left alone after its models could
// not be fetched.
var schemaRetry = 5 * time.Minute

type yangFile struct {
	Name      string     `json:"name"`
	Revision  string     `json:"revision"`
	Submodule []yangFile `json:"submodule"`
}

func (f yangFile) file() string {
	if f.Revision == "" {
		return f.Name + ".yang"
	}
	return f.Name + "@" + f.Revision + ".yang"
}

// presenceNames returns the names of the containers in a YANG module
// that have a presence statement. It reads the statements of the
// module without knowing what they mean: a keyword, an argument, and
// then either a semicolon or a block of more statements.
func presenceNames(text string) []string {
	type frame struct{ keyword, arg string }
	var stack []frame
	var out []string
	t := yangTokens{s: text}
	for {
		keyword, ok := t.next()
		if !ok {
			return out
		}
		if keyword == "}" {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		// The argument, if there is one, may be several strings
		// joined with plus signs.
		arg := ""
		end := ""
		for {
			tok, ok := t.next()
			if !ok {
				return out
			}
			if tok == ";" || tok == "{" {
				end = tok
				break
			}
			if tok != "+" {
				arg += tok
			}
		}
		if keyword == "presence" && len(stack) > 0 && stack[len(stack)-1].keyword == "container" {
			out = append(out, stack[len(stack)-1].arg)
		}
		if end == "{" {
			stack = append(stack, frame{keyword, arg})
		}
	}
}

// yangTokens splits YANG text into tokens: braces, semicolons, plus
// signs between strings, and words or quoted strings. Comments are
// skipped.
type yangTokens struct {
	s string
	i int
}

func (t *yangTokens) next() (string, bool) {
	s := t.s
	for t.i < len(s) {
		switch c := s[t.i]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			t.i++
		case strings.HasPrefix(s[t.i:], "//"):
			if n := strings.IndexByte(s[t.i:], '\n'); n >= 0 {
				t.i += n
			} else {
				t.i = len(s)
			}
		case strings.HasPrefix(s[t.i:], "/*"):
			if n := strings.Index(s[t.i+2:], "*/"); n >= 0 {
				t.i += n + 4
			} else {
				t.i = len(s)
			}
		case c == '{' || c == '}' || c == ';' || c == '+':
			t.i++
			return string(c), true
		case c == '"' || c == '\'':
			start := t.i + 1
			j := start
			for j < len(s) && s[j] != c {
				if c == '"' && s[j] == '\\' {
					j++
				}
				j++
			}
			if j > len(s) {
				j = len(s)
			}
			t.i = j + 1
			return s[start:j], true
		default:
			start := t.i
			for t.i < len(s) && !strings.ContainsRune(" \t\r\n{};", rune(s[t.i])) {
				// A comment can start right after a word.
				if strings.HasPrefix(s[t.i:], "//") || strings.HasPrefix(s[t.i:], "/*") {
					break
				}
				t.i++
			}
			return s[start:t.i], true
		}
	}
	return "", false
}
