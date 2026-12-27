// Package xds translates RateLimitConfig custom resources into the xDS
// RateLimitConfig resources that ratelimit consumes, and serves them over ADS (SotW).
package xds

import (
	"errors"
	"fmt"
	"strings"

	rlsconf "github.com/envoyproxy/go-control-plane/ratelimit/config/ratelimit/v3"

	v1 "github.com/mugioka/ratelimit-autopilot/api/v1alpha1"
)

var units = map[string]rlsconf.RateLimitUnit{
	"second": rlsconf.RateLimitUnit_SECOND,
	"minute": rlsconf.RateLimitUnit_MINUTE,
	"hour":   rlsconf.RateLimitUnit_HOUR,
	"day":    rlsconf.RateLimitUnit_DAY,
}

// Path identifies a descriptor in the tree, e.g. "header_match=web/user=*".
func Path(parent string, d v1.Descriptor) string {
	seg := d.Key + "=" + d.Value
	if parent == "" {
		return seg
	}
	return parent + "/" + seg
}

// Walk visits every descriptor in depth-first order.
func Walk(ds []v1.Descriptor, parent string, fn func(path string, d v1.Descriptor)) {
	for _, d := range ds {
		p := Path(parent, d)
		fn(p, d)
		Walk(d.Descriptors, p, fn)
	}
}

// Validate checks what the CRD schema cannot, because nested descriptors are schemaless.
func Validate(spec v1.RateLimitConfigSpec) error {
	var errs []error
	seen := map[string]bool{}
	Walk(spec.Descriptors, "", func(path string, d v1.Descriptor) {
		if d.Key == "" {
			errs = append(errs, fmt.Errorf("%s: key is required", path))
		}
		if seen[path] {
			errs = append(errs, fmt.Errorf("%s: duplicate descriptor", path))
		}
		seen[path] = true
		if rl := d.RateLimit; rl != nil && !rl.Unlimited {
			if _, ok := units[strings.ToLower(rl.Unit)]; !ok {
				errs = append(errs, fmt.Errorf("%s: unit must be one of second, minute, hour, day", path))
			}
		}
		if d.Dynamic != nil && (d.RateLimit == nil || d.RateLimit.Unlimited) {
			errs = append(errs, fmt.Errorf("%s: dynamic requires a finite rate_limit", path))
		}
	})
	return errors.Join(errs...)
}

// Translate builds the xDS RateLimitConfig for one CR. Effective values come from
// status; descriptors without one use the value written in spec.
func Translate(obj *v1.RateLimitConfig) (*rlsconf.RateLimitConfig, error) {
	if err := Validate(obj.Spec); err != nil {
		return nil, err
	}
	effective := map[string]uint32{}
	for _, e := range obj.Status.Effective {
		effective[e.Path] = e.RequestsPerUnit
	}
	return &rlsconf.RateLimitConfig{
		// Resource names must be unique across CRs; domains are checked separately.
		Name:        obj.Namespace + "/" + obj.Name,
		Domain:      obj.Spec.Domain,
		Descriptors: translateDescriptors(obj.Spec.Descriptors, "", effective),
	}, nil
}

func translateDescriptors(ds []v1.Descriptor, parent string, effective map[string]uint32) []*rlsconf.RateLimitDescriptor {
	if len(ds) == 0 {
		return nil
	}
	out := make([]*rlsconf.RateLimitDescriptor, 0, len(ds))
	for _, d := range ds {
		p := Path(parent, d)
		rd := &rlsconf.RateLimitDescriptor{
			Key:            d.Key,
			Value:          d.Value,
			ShadowMode:     d.ShadowMode,
			DetailedMetric: d.DetailedMetric,
			Descriptors:    translateDescriptors(d.Descriptors, p, effective),
		}
		if rl := d.RateLimit; rl != nil {
			pol := &rlsconf.RateLimitPolicy{
				Unit:            units[strings.ToLower(rl.Unit)],
				RequestsPerUnit: rl.RequestsPerUnit,
				Unlimited:       rl.Unlimited,
				Name:            rl.Name,
			}
			if d.Dynamic != nil {
				if v, ok := effective[p]; ok {
					pol.RequestsPerUnit = v
				}
			}
			for _, r := range rl.Replaces {
				pol.Replaces = append(pol.Replaces, &rlsconf.RateLimitReplace{Name: r.Name})
			}
			rd.RateLimit = pol
		}
		out = append(out, rd)
	}
	return out
}
