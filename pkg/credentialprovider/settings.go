package credentialprovider

import (
	"cmp"
	"time"

	"k8s.io/klog/v2"
)

const (
	defaultDescribeInterval = 5 * time.Minute
	defaultCARetention      = 168 * time.Hour
	// MinTokenRefreshInterval and MinDescribeInterval are the smallest intervals a setting may ask for. The
	// vela-core webhook refuses smaller annotation values, and the flags refuse them at startup; a smaller value
	// that still reaches the resolver is raised to the minimum.
	MinTokenRefreshInterval = time.Minute
	MinDescribeInterval     = time.Minute
)

// Settings are a cluster's schedule settings. A zero value means the hub default, then the built-in one.
type Settings struct {
	TokenRefreshInterval time.Duration  // 0: 80% of the credential's life
	DescribeInterval     time.Duration  // 0: 5m
	CARetention          *time.Duration // nil: 168h; 0 drops a CA as soon as the provider stops returning it
}

// settings is Settings resolved for one request.
type settings struct{ refresh, describe, retention time.Duration }

// settings puts the request's settings over the hub defaults over the built-in ones. A negative request value
// is ignored, and a token refresh or describe interval under its minimum is raised, each with one log line per
// cluster and value.
func (r *Resolver) settings(req Request) settings {
	s := settings{
		refresh:   r.requested(req.Cluster, "token refresh interval", req.Settings.TokenRefreshInterval, r.defaults.TokenRefreshInterval),
		describe:  cmp.Or(r.requested(req.Cluster, "describe interval", req.Settings.DescribeInterval, r.defaults.DescribeInterval), defaultDescribeInterval),
		retention: defaultCARetention,
	}
	if s.refresh > 0 && s.refresh < MinTokenRefreshInterval {
		r.logOnce(req.Cluster, "token refresh interval", s.refresh, "Raising a token refresh interval to the minimum of 1m")
		s.refresh = MinTokenRefreshInterval
	}
	if s.describe < MinDescribeInterval {
		r.logOnce(req.Cluster, "describe interval", s.describe, "Raising a describe interval to the minimum of 1m")
		s.describe = MinDescribeInterval
	}
	if p := r.defaults.CARetention; p != nil {
		s.retention = *p
	}
	if p := req.Settings.CARetention; p != nil && *p < 0 {
		r.logOnce(req.Cluster, "CA retention", *p, "Ignoring a negative setting")
	} else if p != nil {
		s.retention = *p
	}
	return s
}

func (r *Resolver) requested(cluster, name string, v, fallback time.Duration) time.Duration {
	if v < 0 {
		r.logOnce(cluster, name, v, "Ignoring a negative setting")
		return fallback
	}
	return cmp.Or(v, fallback)
}

// maxLogged bounds what logOnce remembers: past it, everything is forgotten and logged once more.
const maxLogged = 1024

// logOnce logs msg once per cluster, setting and value.
func (r *Resolver) logOnce(cluster, setting string, v time.Duration, msg string) {
	if _, seen := r.logged.LoadOrStore(cluster+"\x00"+setting+"\x00"+v.String(), struct{}{}); !seen {
		if r.loggedCount.Add(1) > maxLogged {
			r.logged.Clear()
			r.loggedCount.Store(0)
		}
		klog.InfoS(msg, "cluster", cluster, "setting", setting, "value", v)
	}
}
