package certificate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxLeafBody = 256 << 10

// Leaf is a signed X.509 leaf certificate issued by qits-certificates-service.
type Leaf struct {
	Certificate string
	Chain       string
	Serial      string
	NotAfter    time.Time
}

// LeafClient calls POST /certificates/api/leaves on qits-certificates-service with the service's bearer token.
type LeafClient struct {
	Base string
	HTTP *http.Client
}

// IssueLeaf submits a PKCS#10 PEM CSR to POST /certificates/api/leaves and returns the signed leaf and chain.
func (c *LeafClient) IssueLeaf(ctx context.Context, csrPEM string) (Leaf, error) {
	if strings.TrimSpace(csrPEM) == "" {
		return Leaf{}, errors.New("csr is empty")
	}
	payload, err := json.Marshal(struct {
		CSR string `json:"csr"`
	}{CSR: csrPEM})
	if err != nil {
		return Leaf{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.Base, "/")+"/api/leaves", bytes.NewReader(payload))
	if err != nil {
		return Leaf{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return Leaf{}, fmt.Errorf("qits-certificates did not answer: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxLeafBody+1))
	if err != nil {
		return Leaf{}, fmt.Errorf("qits-certificates answer cannot be read: %w", err)
	}
	if len(raw) > maxLeafBody {
		return Leaf{}, errors.New("qits-certificates answer is too large")
	}
	if res.StatusCode != http.StatusCreated {
		var problem struct {
			Error string `json:"error"`
			Name  string `json:"name"`
		}
		if json.Unmarshal(raw, &problem) == nil && problem.Error != "" {
			if problem.Name != "" {
				return Leaf{}, fmt.Errorf("qits-certificates answered %d: %s (%s)", res.StatusCode, problem.Error, problem.Name)
			}
			return Leaf{}, fmt.Errorf("qits-certificates answered %d: %s", res.StatusCode, problem.Error)
		}
		return Leaf{}, fmt.Errorf("qits-certificates answered %d", res.StatusCode)
	}
	var dto struct {
		Certificate string    `json:"certificate"`
		Chain       string    `json:"chain"`
		Serial      string    `json:"serial"`
		NotAfter    time.Time `json:"notAfter"`
	}
	if err := json.Unmarshal(raw, &dto); err != nil {
		return Leaf{}, fmt.Errorf("qits-certificates answer is not valid JSON: %w", err)
	}
	if strings.TrimSpace(dto.Certificate) == "" || strings.TrimSpace(dto.Chain) == "" || strings.TrimSpace(dto.Serial) == "" || dto.NotAfter.IsZero() {
		return Leaf{}, errors.New("qits-certificates answer is incomplete")
	}
	return Leaf{
		Certificate: dto.Certificate,
		Chain:       dto.Chain,
		Serial:      dto.Serial,
		NotAfter:    dto.NotAfter.UTC(),
	}, nil
}
