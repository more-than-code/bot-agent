package runner

import (
	"sort"
	"strconv"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
)

// The structs below are the whole ContainerCreate body. A new field here is
// a new key on the wire. Optional slices use omitempty so an unset command
// is absent rather than an empty value of some other Docker field. HostIp is
// never omitempty: an empty string would publish on every interface.

type emptyObj struct{}

type portBind struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type mountBody struct {
	Type     string `json:"Type"`
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly"`
}

type restartBody struct {
	Name string `json:"Name"`
}

// logConfigBody is the Engine HostConfig.LogConfig. Docker fixes it at
// create, so every container_deploy sets it. Type is always json-file:
// a daemon default of journald or local would make entry_logs miss lines.
// Config values are strings, "<n>m" and "<k>".
type logOptBody struct {
	MaxSize string `json:"max-size"`
	MaxFile string `json:"max-file"`
}

type logConfigBody struct {
	Type   string     `json:"Type"`
	Config logOptBody `json:"Config"`
}

type hostConfigBody struct {
	PortBindings  map[string][]portBind `json:"PortBindings,omitempty"`
	Mounts        []mountBody           `json:"Mounts,omitempty"`
	RestartPolicy restartBody           `json:"RestartPolicy"`
	NetworkMode   string                `json:"NetworkMode"`
	CgroupnsMode  string                `json:"CgroupnsMode"`
	PidsLimit     int64                 `json:"PidsLimit"`
	Memory        int64                 `json:"Memory,omitempty"`
	MemorySwap    int64                 `json:"MemorySwap,omitempty"`
	LogConfig     logConfigBody         `json:"LogConfig"`
	// CapDrop and SecurityOpt are set only in host network mode (v1.21
	// item 7), so a bridge container's body is unchanged.
	CapDrop     []string `json:"CapDrop,omitempty"`
	SecurityOpt []string `json:"SecurityOpt,omitempty"`
}

// endpointBody is one EndpointsConfig value. The project endpoint always
// has its alias. A v1.13 shared endpoint has none, so the key is omitted.
type endpointBody struct {
	Aliases []string `json:"Aliases,omitempty"`
}

type networkConfigBody struct {
	EndpointsConfig map[string]endpointBody `json:"EndpointsConfig"`
}

// healthcheckBody is the Engine ContainerCreate Healthcheck object.
// API v1.47 already accepts it. Durations are nanoseconds, the same unit as
// time.Duration. The inner numbers are not omitempty: StartPeriod 0 is sent.
// Test is "CMD" plus the catalog argv. The key is omitted when the spec has
// no healthcheck, so the image keeps its own check.
type healthcheckBody struct {
	Test        []string `json:"Test"`
	Interval    int64    `json:"Interval"`
	Timeout     int64    `json:"Timeout"`
	Retries     int      `json:"Retries"`
	StartPeriod int64    `json:"StartPeriod"`
}

type createBody struct {
	Image            string              `json:"Image"`
	Cmd              []string            `json:"Cmd,omitempty"`
	Entrypoint       []string            `json:"Entrypoint,omitempty"`
	Env              []string            `json:"Env,omitempty"`
	Labels           map[string]string   `json:"Labels"`
	ExposedPorts     map[string]emptyObj `json:"ExposedPorts,omitempty"`
	User             string              `json:"User,omitempty"`
	Healthcheck      *healthcheckBody    `json:"Healthcheck,omitempty"`
	HostConfig       hostConfigBody      `json:"HostConfig"`
	NetworkingConfig networkConfigBody   `json:"NetworkingConfig"`
}

// privateAddr is the host's private address (v1.34), "" when the spec has
// no private port. hostEnvSum is the SHA-256 of the merged host env file (v1.21 item 4),
// stored as LabelHostEnv; "" when the entry has none.
func buildCreate(project, entry, digest, specHash, envHash, host string, spec images.ImageSpec, env map[string]string, files []images.MountFile, patterns []string, allowPublic bool, privateAddr, hostEnvSum, cgroupns string) ([]byte, string) {
	ref, err := images.Parse(spec.Image)
	if err != nil {
		return nil, programs.ReasonBadSpec
	}
	if !images.ValidDigest(digest) {
		return nil, programs.ReasonBadSpec
	}
	pinned, err := images.Parse(ref.Name + "@" + digest)
	if err != nil || !images.Match(ref, patterns) || !images.Match(pinned, patterns) {
		return nil, programs.ReasonPolicy
	}
	net, ok := images.NetworkName(project)
	if !ok {
		return nil, programs.ReasonBadSpec
	}
	sizeMB, logFiles, ok := images.LogLimit(spec)
	if !ok {
		return nil, programs.ReasonBadSpec
	}
	restart := spec.Restart
	if spec.Kind == "job" {
		restart = "no"
	}
	body := createBody{
		Image:  pinned.Name + "@" + digest,
		Labels: containerLabels(project, entry, specHash, envHash, host, images.FilesHash(files)),
		HostConfig: hostConfigBody{
			RestartPolicy: restartBody{Name: restart},
			NetworkMode:   net,
			CgroupnsMode:  cgroupns,
			PidsLimit:     1024,
			LogConfig: logConfigBody{
				Type: "json-file",
				Config: logOptBody{
					MaxSize: strconv.Itoa(sizeMB) + "m",
					MaxFile: strconv.Itoa(logFiles),
				},
			},
		},
		NetworkingConfig: networkConfigBody{
			EndpointsConfig: map[string]endpointBody{
				net: {Aliases: []string{entry}},
			},
		},
	}
	if hostEnvSum != "" {
		body.Labels[images.LabelHostEnv] = hostEnvSum
	}
	// v1.21 item 3: host networking. Docker NetworkMode host, no endpoint
	// and no published port; ports[].host is only the agent's loopback
	// health-check port. Validate already refused shared networks.
	hostNet := spec.HostNetwork()
	if hostNet {
		if len(spec.Networks) > 0 {
			return nil, programs.ReasonBadSpec
		}
		body.HostConfig.NetworkMode = images.NetworkHost
		body.HostConfig.CapDrop = []string{"NET_RAW"}
		body.HostConfig.SecurityOpt = []string{"no-new-privileges"}
		body.NetworkingConfig.EndpointsConfig = map[string]endpointBody{}
		body.Labels[images.LabelHostNetwork] = "true"
	}
	// v1.13: one endpoint per shared network, no alias and no fixed address.
	// NetworkMode stays the project network. A shared name equal to the
	// project network (a project slug starting "shared-") is refused.
	for _, n := range spec.Networks {
		shared, ok := images.SharedNetworkName(n)
		if !ok {
			return nil, programs.ReasonBadSpec
		}
		if shared == net {
			return nil, programs.ReasonConflict
		}
		body.NetworkingConfig.EndpointsConfig[shared] = endpointBody{}
	}
	if len(spec.Command) > 0 {
		body.Cmd = append([]string(nil), spec.Command...)
	}
	if len(spec.Entrypoint) > 0 {
		body.Entrypoint = append([]string(nil), spec.Entrypoint...)
	}
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			body.Env = append(body.Env, k+"="+env[k])
		}
	}
	if spec.User != "" {
		body.User = spec.User
	}
	if len(spec.Ports) > 0 && !hostNet {
		body.ExposedPorts = map[string]emptyObj{}
		body.HostConfig.PortBindings = map[string][]portBind{}
		for _, p := range spec.Ports {
			ip := "127.0.0.1"
			if p.Public {
				if !allowPublic {
					return nil, programs.ReasonPolicy
				}
				ip = "0.0.0.0"
			}
			key := strconv.Itoa(p.Container) + "/tcp"
			body.ExposedPorts[key] = emptyObj{}
			body.HostConfig.PortBindings[key] = append(body.HostConfig.PortBindings[key], portBind{
				HostIP: ip, HostPort: strconv.Itoa(p.Host),
			})
			// v1.34: a private port keeps loopback, which the health probe
			// and the edge dial, and adds the private address.
			if p.Private {
				if p.Public || privateAddr == "" {
					return nil, programs.ReasonBadSpec
				}
				body.HostConfig.PortBindings[key] = append(body.HostConfig.PortBindings[key], portBind{
					HostIP: privateAddr, HostPort: strconv.Itoa(p.Host),
				})
			}
		}
	}
	for _, v := range spec.Volumes {
		src, ok := images.VolumeName(project, v.Name)
		if !ok {
			return nil, programs.ReasonBadSpec
		}
		body.HostConfig.Mounts = append(body.HostConfig.Mounts, mountBody{
			Type: "volume", Source: src, Target: v.Target, ReadOnly: v.ReadOnly,
		})
	}
	// An existing slot may contain other valid 0444 files from a previous
	// generation. Only the files listed in this request are mounted.
	for _, f := range files {
		src, ok := images.MountSource(project, entry, f.Name)
		if !ok {
			return nil, programs.ReasonBadSpec
		}
		// ReadOnly is fixed. mountBody has no BindOptions field, so the
		// JSON has none. Source is the production store path, not a test root.
		body.HostConfig.Mounts = append(body.HostConfig.Mounts, mountBody{
			Type: "bind", Source: src, Target: f.Target, ReadOnly: true,
		})
	}
	if spec.MemoryMB != nil {
		mem := int64(*spec.MemoryMB) * 1024 * 1024
		body.HostConfig.Memory = mem
		body.HostConfig.MemorySwap = mem
	}
	// v1.9: a service with an on_unhealthy action carries its policy, so
	// the agent's supervisor can read it back after a restart.
	for k, v := range images.PolicyLabels(spec) {
		body.Labels[k] = v
	}
	if spec.Healthcheck != nil {
		hc := spec.Healthcheck
		body.Healthcheck = &healthcheckBody{
			Test:        append([]string{"CMD"}, hc.Test...),
			Interval:    int64(hc.IntervalSec) * int64(time.Second),
			Timeout:     int64(hc.TimeoutSec) * int64(time.Second),
			Retries:     hc.Retries,
			StartPeriod: int64(hc.StartPeriodSec) * int64(time.Second),
		}
	}
	raw, err := marshalJSON(body)
	if err != nil {
		return nil, programs.ReasonDocker
	}
	return raw, ""
}

func containerLabels(project, entry, specHash, envHash, host, filesHash string) map[string]string {
	labels := map[string]string{
		images.LabelOwner:    images.OwnerValue,
		images.LabelHost:     host,
		images.LabelProject:  project,
		images.LabelEntry:    entry,
		images.LabelSpecHash: specHash,
	}
	if filesHash != "" {
		labels[images.LabelFilesHash] = filesHash
	}
	if envHash != "" {
		labels[images.LabelEnvHash] = envHash
	}
	return labels
}
