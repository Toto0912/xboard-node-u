package model

type CustomRouteRule struct {
	Name     string
	Disabled bool
	Match    RouteMatch
	Action   RouteAction
}

type RouteMatch struct {
	Domains        []string
	DomainSuffixes []string
	IPCIDRs        []string
	Ports          []string
	Networks       []string
	SourceCIDRs    []string
	SourcePorts    []string
}

type RouteAction struct {
	Type   string
	Target string
}

// OutboundTag preserves the block fallback for actions without a usable target.
func (a RouteAction) OutboundTag() string {
	switch a.Type {
	case "direct":
		return "direct"
	case "route":
		if a.Target != "" {
			return a.Target
		}
	}
	return "block"
}
