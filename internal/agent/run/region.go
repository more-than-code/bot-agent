package run

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

const (
	// regionWait bounds all of a provider's answers together.
	regionWait       = 2 * time.Second
	maxRegionAnswer  = 1 << 10
	maxRegionHeaders = 4 << 10
)

var regionCode = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

// regionAsk is how one provider tells a machine its region. Its address
// answers only inside that provider.
type regionAsk struct {
	base string
	path string
	// header is sent with the question.
	header, value string
	// token, when set, is the header of a session token asked for first.
	// With "-ttl-seconds" added it carries the token's life.
	token string
	// zone says the answer is a zone's full name, not a region.
	zone bool
}

var regionAsks = map[string]regionAsk{
	protocol.ProviderAWS: {
		base: "http://169.254.169.254", path: "/latest/meta-data/placement/region",
		token: "X-aws-ec2-metadata-token",
	},
	protocol.ProviderGCP: {
		base: "http://169.254.169.254", path: "/computeMetadata/v1/instance/zone",
		header: "Metadata-Flavor", value: "Google", zone: true,
	},
	protocol.ProviderAzure: {
		base: "http://169.254.169.254", path: "/metadata/instance/compute/location?api-version=2019-06-01&format=text",
		header: "Metadata", value: "true",
	},
	protocol.ProviderAlibaba: {
		base: "http://100.100.100.200", path: "/latest/meta-data/region-id",
		token: "X-aliyun-ecs-metadata-token",
	},
}

// specs is hello.specs with the region the provider answered.
func (a *agent) specs() *protocol.HostSpecs {
	s := a.col.Specs()
	if a.region != "" {
		s.Region = &a.region
	}
	return s
}

// learnRegion asks the host's provider for the region until it has answered
// once (agent-protocol v1.41). A host at no known provider asks nothing.
func (a *agent) learnRegion(ctx context.Context) {
	if a.region != "" {
		return
	}
	provider := a.col.Specs().Provider
	if provider == nil {
		return
	}
	if _, known := regionAsks[*provider]; known {
		a.region = a.opt.AskRegion(ctx, *provider)
	}
}

// askRegion is the region's code, or "" when the provider gave no good answer.
func askRegion(ctx context.Context, provider string) string {
	ask, ok := regionAsks[provider]
	if !ok {
		return ""
	}
	region, err := ask.region(ctx)
	if err != nil {
		return ""
	}
	return region
}

func (q regionAsk) region(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, regionWait)
	defer cancel()
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true, MaxResponseHeaderBytes: maxRegionHeaders},
	}
	header, value := q.header, q.value
	if q.token != "" {
		token, err := fetchText(ctx, client, http.MethodPut, q.base+"/latest/api/token", q.token+"-ttl-seconds", "60")
		if err != nil {
			return "", err
		}
		header, value = q.token, token
	}
	region, err := fetchText(ctx, client, http.MethodGet, q.base+q.path, header, value)
	if err != nil {
		return "", err
	}
	if q.zone {
		// projects/<number>/zones/<region>-<letter>
		_, zone, _ := strings.Cut(region, "/zones/")
		region = zone[:max(strings.LastIndex(zone, "-"), 0)]
	}
	// Azure answers some regions in capitals, NewZealandNorth; its code is
	// in lower case.
	region = strings.ToLower(region)
	if !regionCode.MatchString(region) {
		return "", errors.New("region answer")
	}
	return region, nil
}

// fetchText is the whole answer of a 200, of at most maxRegionAnswer bytes.
func fetchText(ctx context.Context, client *http.Client, method, url, header, value string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set(header, value)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRegionAnswer+1))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK || len(body) > maxRegionAnswer {
		return "", errors.New("provider answer")
	}
	return strings.TrimSpace(string(body)), nil
}
