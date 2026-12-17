package config

import (
	"fmt"
	"hash/fnv"
	"math"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Automatic ports (`port: auto`) and references to other services (`${services.api.port}`, `${services.api.url}`).
//
// Both are resolved on the merged document (orbit.yaml, the active profiles and orbit.local.yaml, already
// interpolated with ${VAR}), before the services are parsed, so a reference can stand anywhere a string can: a
// command, an env var, a health URL, the `ports` of a container, a task...

// AutoPortRange is where `port: auto` picks ports from: below the ephemeral range of every OS (32768 on Linux, 49152
// on macOS and Windows), so a port chosen today is not one the OS hands to an outgoing connection tomorrow.
const (
	AutoPortMin = 10000
	AutoPortMax = 19999
)

// AutoPorts gives the services of a project that set `port: auto` their port. It must answer the same for every load
// of the same project (the daemon, the TUI and the CLI each load it), so the state package replaces it with one that
// remembers what it chose; this default, used by tests and by programs that do not link it, only picks.
//
// wanted are the services that need a port; reserved are ports the project already uses, which must not be chosen.
var AutoPorts = defaultAutoPorts

// PeekAutoPorts is like AutoPorts, but never creates directories or writes ports.json on disk (used by ReadOnly loads).
var PeekAutoPorts = defaultAutoPorts

func defaultAutoPorts(root, project string, wanted []string, reserved map[int]bool) (map[string]int, error) {
	out := map[string]int{}
	taken := cloneSet(reserved)
	for _, name := range wanted {
		p := PickPort(root+"\x00"+name, taken)
		if p == 0 {
			return nil, fmt.Errorf("no free port between %d and %d", AutoPortMin, AutoPortMax)
		}
		out[name] = p
		taken[p] = true
	}
	return out, nil
}

// PickPort returns a free port of the auto range that is not in avoid, 0 when there is none. The search starts at a
// port derived from seed, so a service tends to get the same port even when nothing remembered it.
func PickPort(seed string, avoid map[int]bool) int {
	h := fnv.New32a()
	h.Write([]byte(seed))
	size := AutoPortMax - AutoPortMin + 1
	start := int(h.Sum32() % uint32(size))
	for i := range size {
		p := AutoPortMin + (start+i)%size
		if !avoid[p] && PortFree(p) {
			return p
		}
	}
	return 0
}

// PortFree is whether nothing listens on port, on any address. Both binds are needed: on macOS and the BSDs a
// wildcard bind succeeds next to a listener on 127.0.0.1, and on some systems the reverse is true.
func PortFree(port int) bool {
	for _, addr := range []string{":" + strconv.Itoa(port), "127.0.0.1:" + strconv.Itoa(port)} {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return false
		}
		l.Close()
	}
	if l, err := net.Listen("tcp6", "[::1]:"+strconv.Itoa(port)); err == nil {
		l.Close()
	} else if strings.Contains(strings.ToLower(err.Error()), "address already in use") || strings.Contains(strings.ToLower(err.Error()), "bind") {
		// IPv6-only listener holds this port (ignore EAFNOSUPPORT / no IPv6 interface)
		if !strings.Contains(strings.ToLower(err.Error()), "cannot assign") && !strings.Contains(strings.ToLower(err.Error()), "not supported") {
			return false
		}
	}
	return true
}

func cloneSet(m map[int]bool) map[int]bool {
	out := make(map[int]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// serviceRefRe matches `${services.<name>.<attr>}` and `${self.<attr>}`, with an optional `:-default`.
var serviceRefRe = regexp.MustCompile(`\$\{(?:services|self)\.[^}]*\}`)

// serviceRefAttrs are what a reference can ask a service for.
var serviceRefAttrs = []string{"port", "url"}

// refShape is what follows `services.` (or `self.`, with an empty service) in a reference, without its default:
// <service>.port, <service>.port.<port name> or <service>.url. Service names may hold dots, so the attribute is the
// last `.port` or `.url`.
var refShape = regexp.MustCompile(`^(?:(.+)\.)?(port|url)(?:\.([A-Za-z][A-Za-z0-9_-]*))?$`)

// PortNameRe is what the name of one of the ports of a service (`port: { http: auto, management: auto }`) may be.
var PortNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)

// portRef is a parsed `${services.api.port.http:-8080}`.
type portRef struct {
	svc, attr, name string
	def             string
	hasDef          bool
}

func (r portRef) String() string {
	s := "${services." + r.svc + "." + r.attr
	if r.name != "" {
		s += "." + r.name
	}
	return s + "}"
}

// parseRef reads a reference. self is the service whose definition holds it, "" outside of one. ok is false when it
// does not have the shape of one; svc and attr then hold the best guess, for the error.
func parseRef(ref, self, path string) (r portRef, ok bool) {
	inner := strings.TrimSuffix(strings.TrimPrefix(ref, "${"), "}")
	isSelf := strings.HasPrefix(inner, "self.")
	if isSelf {
		inner = strings.TrimPrefix(inner, "self.")
	} else {
		inner = strings.TrimPrefix(inner, "services.")
	}
	// the default starts at the first `:-` that leaves a reference before it (a default may hold dots, colons…)
	body := inner
	for i := 0; ; {
		j := strings.Index(inner[i:], ":-")
		if j == -1 {
			break
		}
		if refShape.MatchString(inner[:i+j]) {
			body, r.def, r.hasDef = inner[:i+j], inner[i+j+2:], true
			break
		}
		i += j + 2
	}
	m := refShape.FindStringSubmatch(body)
	if m == nil || isSelf != (m[1] == "") {
		r.attr = body
		if i := strings.LastIndex(body, "."); i != -1 && !isSelf {
			r.svc, r.attr = body[:i], body[i+1:]
		}
		if isSelf {
			r.svc = self
		}
		return r, false
	}
	r.svc, r.attr, r.name = m[1], m[2], m[3]
	if isSelf {
		if self == "" {
			fail(ref+" only works inside a service: use ${services.<name>."+body+"}", path)
		}
		r.svc = self
	}
	return r, true
}

// portKey is how a port chosen by `port: auto` is remembered (ports.json): the service, and the name of the port for
// one of several. A service name cannot hold a slash, so the two never clash.
func portKey(svc, name string) string {
	if name == "" {
		return svc
	}
	return svc + "/" + name
}

// PortKey is portKey for callers outside the package.
func PortKey(svc, name string) string { return portKey(svc, name) }

// portRefs resolves `port: auto` and the `${services.<name>.<attr>}` (and `${self.<attr>}`) references of doc, in
// place. imported are the services read from compose files. It returns the ports chosen automatically, by portKey.
func portRefs(doc *Map, imported map[string]*ServiceConfig, importedOrder []string, removed map[string]string, root, project string, readOnly bool, picker func(root, project string, wanted []string, reserved map[int]bool) (map[string]int, error), check func(func()) bool, warn func(string)) map[string]bool {
	raw := asRecord(doc.Get("services"), "services")
	names := slices.Clone(raw.Keys())
	for _, n := range importedOrder {
		if !raw.Has(n) && removed[n] == "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}

	validPort := func(v any) int {
		if _, isBool := v.(bool); isBool {
			return 0
		}
		if n := toNumber(v); !math.IsNaN(n) && n == math.Trunc(n) && n > 0 && n <= 65535 {
			return int(n)
		}
		return 0
	}
	isAuto := func(v any) bool {
		s, ok := v.(string)
		return ok && strings.TrimSpace(s) == "auto"
	}

	// the port of every service, as parseService will read it, and its named ports (`port: { http: …, … }`)
	ports := map[string]int{}
	named := map[string]map[string]int{}
	namedOrder := map[string][]string{}
	auto := map[string]bool{}
	var wanted []string
	reserved := map[int]bool{}
	for _, name := range names {
		rec, _ := raw.Get(name).(*Map)
		if rec != nil && rec.Has("port") {
			switch v := rec.Get("port").(type) {
			case *Map:
				named[name] = map[string]int{}
				for _, pn := range v.Keys() {
					namedOrder[name] = append(namedOrder[name], pn)
					if isAuto(v.Get(pn)) {
						auto[portKey(name, pn)] = true
						wanted = append(wanted, portKey(name, pn))
					} else if p := validPort(v.Get(pn)); p != 0 {
						named[name][pn] = p
						reserved[p] = true
					}
					// an invalid one is reported by parseService
				}
			default:
				if isAuto(v) {
					auto[name] = true
					wanted = append(wanted, name)
				} else if p := validPort(v); p != 0 {
					ports[name] = p
				}
			}
		} else if base := imported[name]; base != nil && base.Port != 0 {
			ports[name] = base.Port
		} else if rec != nil && rec.Has("ports") {
			switch pv := rec.Get("ports").(type) {
			case string:
				if hp := hostPortOf(pv); hp != 0 {
					ports[name] = hp
				}
			case []any:
				for _, p := range pv {
					if hp := hostPortOf(jsString(p)); hp != 0 {
						ports[name] = hp
						break
					}
				}
			}
		}
		if p := ports[name]; p != 0 {
			reserved[p] = true
		}
	}
	if len(wanted) > 0 {
		check(func() {
			p := picker
			if p == nil {
				p = AutoPorts
				if readOnly {
					p = PeekAutoPorts
				}
			}
			chosen, err := p(root, project, wanted, reserved)
			if err != nil {
				svc, pn, _ := strings.Cut(wanted[0], "/")
				at := "services." + svc + ".port"
				if pn != "" {
					at += "." + pn
				}
				fail("port: auto: "+err.Error(), at)
			}
			for _, key := range wanted {
				svc, pn, isNamed := strings.Cut(key, "/")
				if isNamed {
					named[svc][pn] = chosen[key]
					raw.Get(svc).(*Map).Get("port").(*Map).Set(pn, int64(chosen[key]))
				} else {
					ports[svc] = chosen[key]
					raw.Get(svc).(*Map).Set("port", int64(chosen[key]))
				}
			}
		})
	}
	// the main port of a service with several is the first one
	for name, order := range namedOrder {
		if len(order) > 0 {
			ports[name] = named[name][order[0]]
		}
	}

	// missing is what a reference to a service that is not there becomes: its default, or "" with a warning when a
	// profile (or orbit.local.yaml) removed it, since the service that holds the reference may never use it
	missing := func(r portRef, path string) (string, bool) {
		if slices.Contains(names, r.svc) {
			return "", false
		}
		if r.hasDef {
			return r.def, true
		}
		if by := removed[r.svc]; by != "" {
			attr := r.attr
			if r.name != "" {
				attr += "." + r.name
			}
			warn(fmt.Sprintf("%s: %s is empty because %s removed %q (give it a default: ${services.%s.%s:-…})", path, r, by, r.svc, r.svc, attr))
			return "", true
		}
		msg := fmt.Sprintf("reference to unknown service %q", r.svc)
		if sug := Suggest(r.svc, names); sug != "" {
			msg += fmt.Sprintf(" — did you mean %q?", sug)
		}
		fail(msg, path)
		return "", true
	}
	portOf := func(r portRef, path string) string {
		if v, gone := missing(r, path); gone {
			return v
		}
		if r.name != "" {
			p, ok := named[r.svc][r.name]
			if ok && p != 0 {
				return strconv.Itoa(p)
			}
			if r.hasDef {
				return r.def
			}
			if order := namedOrder[r.svc]; len(order) > 0 {
				fail(fmt.Sprintf("service %q has no port named %q (its ports: %s)", r.svc, r.name, strings.Join(order, ", ")), path)
			}
			fail(fmt.Sprintf("service %q has a single port: refer to it as ${services.%s.port}", r.svc, r.svc), path)
		}
		p := ports[r.svc]
		if p == 0 {
			if r.hasDef {
				return r.def
			}
			fail(fmt.Sprintf("service %q has no port to refer to (set `port:` on it, or `port: auto`)", r.svc), path)
		}
		return strconv.Itoa(p)
	}
	// the `url` of a service may refer to ports (its own included) but not to other urls, so it resolves in one step.
	// They are read before the walk below rewrites them, so the outcome does not depend on the order of the services.
	urls := map[string]string{}
	for _, name := range names {
		if rec, _ := raw.Get(name).(*Map); rec != nil && rec.Get("url") != nil {
			urls[name] = jsString(rec.Get("url"))
		} else if base := imported[name]; base != nil {
			urls[name] = base.URL
		}
	}
	urlOf := func(r portRef, path string) string {
		if v, gone := missing(r, path); gone {
			return v
		}
		if r.name != "" {
			fail(fmt.Sprintf("%s: a url has no name; use http://localhost:${services.%s.port.%s}", r, r.svc, r.name), path)
		}
		u := urls[r.svc]
		if u == "" {
			if ports[r.svc] == 0 && r.hasDef {
				return r.def
			}
			return "http://localhost:" + portOf(portRef{svc: r.svc, attr: "port"}, path)
		}
		return serviceRefRe.ReplaceAllStringFunc(u, func(ref string) string {
			inner, ok := parseRef(ref, r.svc, path)
			if !ok || inner.attr != "port" {
				fail(fmt.Sprintf("the url of %q can only refer to ports, not to %s", r.svc, ref), path)
			}
			return portOf(inner, path)
		})
	}

	// self is the service whose definition is being walked, "" outside of one
	var resolve func(v any, path, self string) any
	resolve = func(v any, path, self string) any {
		switch x := v.(type) {
		case string:
			if !strings.Contains(x, "${services.") && !strings.Contains(x, "${self.") {
				return x
			}
			out := x
			check(func() {
				out = serviceRefRe.ReplaceAllStringFunc(x, func(ref string) string {
					r, ok := parseRef(ref, self, path)
					switch {
					case ok && r.attr == "port":
						return portOf(r, path)
					case ok && r.attr == "url":
						return urlOf(r, path)
					}
					msg := fmt.Sprintf("%s: a service reference ends in .port, .port.<name> or .url", ref)
					if sug := Suggest(r.attr, serviceRefAttrs); sug != "" {
						msg += fmt.Sprintf(" — did you mean .%s?", sug)
					}
					fail(msg, path)
					return ""
				})
			})
			return out
		case []any:
			for i, e := range x {
				x[i] = resolve(e, fmt.Sprintf("%s[%d]", path, i), self)
			}
		case *Map:
			for _, k := range x.Keys() {
				at := k
				if path != "" {
					at = path + "." + k
				}
				inner := self
				if x == raw {
					inner = k
				}
				x.vals[k] = resolve(x.vals[k], at, inner)
			}
		}
		return v
	}
	resolve(doc, "", "")
	return auto
}
