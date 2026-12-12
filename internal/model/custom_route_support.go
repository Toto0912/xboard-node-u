package model

func RouteSupportMatrix() map[string]KernelRouteSupport {
	common := func() KernelRouteSupport {
		return KernelRouteSupport{
			Matchers: []string{"domains", "domain_suffixes", "ip_cidrs", "ports", "networks", "source_cidrs", "source_ports"},
			Actions:  []string{"block", "direct", "route"},
		}
	}
	return map[string]KernelRouteSupport{"xray": common(), "singbox": common()}
}

type KernelRouteSupport struct {
	Matchers []string
	Actions  []string
}
