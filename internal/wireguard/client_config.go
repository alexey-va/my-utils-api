package wireguard

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var amneziaIntegerFields = [...]string{"Jc", "Jmin", "Jmax", "S1", "S2", "S3", "S4"}
var amneziaHeaderFields = [...]string{"H1", "H2", "H3", "H4"}

func RenderClientConfig(privateKey, address, dns, serverPublicKey, endpoint string) (string, error) {
	return renderClientConfig(privateKey, address, dns, serverPublicKey, endpoint, nil)
}

func renderClientConfig(privateKey, address, dns, serverPublicKey, endpoint string, amneziaParameters map[string]string) (string, error) {
	for _, value := range []string{privateKey, address, dns, serverPublicKey, endpoint} {
		if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\r\n") {
			return "", errors.New("WireGuard config value is invalid")
		}
	}
	var obfuscation strings.Builder
	if amneziaParameters != nil {
		if err := validateAmneziaParameters(amneziaParameters); err != nil {
			return "", err
		}
		for _, fields := range [][]string{amneziaIntegerFields[:], amneziaHeaderFields[:]} {
			for _, name := range fields {
				fmt.Fprintf(&obfuscation, "%s = %s\n", name, amneziaParameters[name])
			}
		}
	}
	return fmt.Sprintf(`[Interface]
PrivateKey = %s
Address = %s/32
DNS = %s
MTU = 1280
%s
[Peer]
PublicKey = %s
Endpoint = %s
AllowedIPs = 0.0.0.0/0
PersistentKeepalive = 25
`, privateKey, address, dns, obfuscation.String(), serverPublicKey, endpoint), nil
}

func validateAmneziaParameters(parameters map[string]string) error {
	if len(parameters) != len(amneziaIntegerFields)+len(amneziaHeaderFields) {
		return errors.New("AmneziaWG requires exactly Jc, Jmin, Jmax, S1–S4 and H1–H4")
	}
	numbers := make(map[string]uint64, len(amneziaIntegerFields))
	for _, name := range amneziaIntegerFields {
		value := parameters[name]
		number, err := strconv.ParseUint(value, 10, 16)
		if err != nil || len(value) > 5 {
			return fmt.Errorf("AmneziaWG %s must be a decimal integer from 0 to 65535", name)
		}
		numbers[name] = number
	}
	if numbers["Jmin"] > numbers["Jmax"] {
		return errors.New("AmneziaWG Jmin must be less than or equal to Jmax")
	}
	var headers [len(amneziaHeaderFields)][2]uint64
	for i, name := range amneziaHeaderFields {
		minimum, maximum, hasRange := strings.Cut(parameters[name], "-")
		if !hasRange {
			maximum = minimum
		}
		lower, lowerErr := strconv.ParseUint(minimum, 10, 32)
		upper, upperErr := strconv.ParseUint(maximum, 10, 32)
		if lowerErr != nil || upperErr != nil || len(minimum) > 10 || len(maximum) > 10 || lower > upper {
			return fmt.Errorf("AmneziaWG %s must be a decimal integer or ascending range from 0 to 4294967295", name)
		}
		for j, other := range headers[:i] {
			if lower <= other[1] && other[0] <= upper {
				return fmt.Errorf("AmneziaWG %s must not overlap %s", name, amneziaHeaderFields[j])
			}
		}
		headers[i] = [2]uint64{lower, upper}
	}
	return nil
}
