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

// serviceRefRe matches `${services.<name>.<attr>}` and `${self.<attr>}`.
var serviceRefRe = regexp.MustCompile(`\$\{(?:services|self)\.[^}]*\}`)

// serviceRefAttrs are what a reference can ask a service for.
var serviceRefAttrs = []string{"port", "url"}

// portRefs resolves `port: auto` and the `${services.<name>.<attr>}` (and `${self.<attr>}`) references of doc, in place. imported are the
// services read from compose files. It returns the services whose port was chosen automatically.
func portRefs(doc *Map, imported map[string]*ServiceConfig, importedOrder []string, removed map[string]string, root, project string, readOnly bool, picker func(root, project string, wanted []string, reserved map[int]bool) (map[string]int, error), check func(func()) bool) map[string]bool {
	raw := asRecord(doc.Get("services"), "services")
	names := slices.Clone(raw.Keys())
	for _, n := range importedOrder {
		if !raw.Has(n) && removed[n] == "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}

	// the port of every service, as parseService will read it
	ports := map[string]int{}
	auto := map[string]bool{}
	var wanted []string
	reserved := map[int]bool{}
	for _, name := range names {
		rec, _ := raw.Get(name).(*Map)
		if rec != nil && rec.Has("port") {
			v := rec.Get("port")
			if s, ok := v.(string); ok && strings.TrimSpace(s) == "auto" {
				auto[name] = true
				wanted = append(wanted, name)
				continue
			}
			if _, isBool := v.(bool); !isBool {
				if n := toNumber(v); !math.IsNaN(n) && n == math.Trunc(n) && n > 0 && n <= 65535 {
					ports[name] = int(n)
				}
			}
			// an invalid port is reported by parseService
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
				fail("port: auto: "+err.Error(), "services."+wanted[0]+".port")
			}
			for _, name := range wanted {
				ports[name] = chosen[name]
				raw.Get(name).(*Map).Set("port", int64(chosen[name]))
			}
		})
	}

	known := func(svc, path string) {
		if slices.Contains(names, svc) {
			return
		}
		msg := fmt.Sprintf("reference to unknown service %q", svc)
		if sug := Suggest(svc, names); sug != "" {
			msg += fmt.Sprintf(" — did you mean %q?", sug)
		}
		fail(msg, path)
	}
	portOf := func(svc, path string) string {
		known(svc, path)
		p := ports[svc]
		if p == 0 {
			fail(fmt.Sprintf("service %q has no port to refer to (set `port:` on it, or `port: auto`)", svc), path)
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
	urlOf := func(svc, path string) string {
		known(svc, path)
		u := urls[svc]
		if u == "" {
			return "http://localhost:" + portOf(svc, path)
		}
		return serviceRefRe.ReplaceAllStringFunc(u, func(ref string) string {
			target, attr := splitRef(ref, svc, path)
			if attr != "port" {
				fail(fmt.Sprintf("the url of %q can only refer to ports, not to %s", svc, ref), path)
			}
			return portOf(target, path)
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
					svc, attr := splitRef(ref, self, path)
					switch attr {
					case "port":
						return portOf(svc, path)
					case "url":
						return urlOf(svc, path)
					}
					msg := fmt.Sprintf("%s: a service reference ends in .port or .url", ref)
					if sug := Suggest(attr, serviceRefAttrs); sug != "" {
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

// splitRef cuts `${services.web-app.port}` into the service and what is asked of it. Service names may hold dots, so
// the attribute is what follows the last one. `${self.port}` is the service self, which is "" outside of a service.
func splitRef(ref, self, path string) (svc, attr string) {
	if inner, ok := strings.CutPrefix(ref, "${self."); ok {
		if self == "" {
			fail(ref+" only works inside a service: use ${services.<name>."+strings.TrimSuffix(inner, "}")+"}", path)
		}
		return self, strings.TrimSuffix(inner, "}")
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(ref, "${services."), "}")
	i := strings.LastIndex(inner, ".")
	if i == -1 {
		return inner, ""
	}
	return inner[:i], inner[i+1:]
}
