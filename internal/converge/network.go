package converge

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/codelif/pi-router/internal/config"
)

// convergeUplink creates or updates the candidate access point profiles.
func (c *Converger) convergeUplink(ctx context.Context, plan *Plan) error {
	existing, err := c.existingConnections(ctx)
	if err != nil {
		return fmt.Errorf("converge: listing connections: %w", err)
	}

	for _, profile := range c.cfg.Uplink.Profiles {
		resource := "networkmanager/" + profile.Name

		desired, err := c.uplinkSettings(profile)
		if err != nil {
			return err
		}

		if _, present := existing[profile.Name]; !present {
			change := plan.add(Change{
				Resource: resource,
				Action:   ActionCreate,
				Detail: fmt.Sprintf("add %s profile for %q on %s",
					profile.Security, profile.SSID, c.cfg.Uplink.Interface),
			})
			if c.DryRun {
				continue
			}
			args := []string{
				"connection", "add",
				"type", "wifi",
				"con-name", profile.Name,
				"ifname", c.cfg.Uplink.Interface,
				"ssid", profile.SSID,
			}
			if _, err := c.nmcli(ctx, args...); err != nil {
				change.Err = err
				continue
			}
			if err := c.applySettings(ctx, profile.Name, desired); err != nil {
				change.Err = err
				continue
			}
			change.Applied = true
			continue
		}

		// The profile exists; find out whether anything actually differs.
		drift, err := c.uplinkDrift(ctx, profile.Name, desired)
		if err != nil {
			return err
		}
		if len(drift) == 0 {
			plan.add(Change{Resource: resource, Action: ActionNoop})
			continue
		}

		change := plan.add(Change{
			Resource: resource,
			Action:   ActionUpdate,
			Detail:   strings.Join(drift, ", "),
		})
		if c.DryRun {
			continue
		}
		if err := c.applySettings(ctx, profile.Name, desired); err != nil {
			change.Err = err
			continue
		}
		change.Applied = true
	}
	return nil
}

// setting is one nmcli property.
type setting struct {
	key   string
	value string
	// secret marks a value that must never appear in a plan or a log.
	secret bool
}

// uplinkSettings builds the desired properties for one profile.
func (c *Converger) uplinkSettings(profile config.UplinkProfile) ([]setting, error) {
	settings := []setting{
		{key: "connection.id", value: profile.Name},
		{key: "connection.interface-name", value: c.cfg.Uplink.Interface},
		{key: "connection.autoconnect", value: "yes"},
		{key: "connection.autoconnect-priority", value: strconv.Itoa(profile.Priority)},
		// Retry forever. A campus access point that is down for an hour must
		// not leave the router permanently disconnected because NetworkManager
		// gave up after four attempts.
		{key: "connection.autoconnect-retries", value: "0"},
		{key: "802-11-wireless.ssid", value: profile.SSID},
		{key: "ipv4.method", value: "auto"},
		// IPv6 is disabled on the uplink because the transparent proxy only
		// handles IPv4; a working IPv6 path would silently bypass it.
		{key: "ipv6.method", value: "disabled"},
	}

	if profile.BSSID != "" {
		settings = append(settings, setting{key: "802-11-wireless.bssid", value: profile.BSSID})
	}
	if profile.Band != "" {
		settings = append(settings, setting{key: "802-11-wireless.band", value: profile.Band})
	}
	if profile.Hidden {
		settings = append(settings, setting{key: "802-11-wireless.hidden", value: "yes"})
	}
	if profile.Powersave != nil {
		// by name, since that is what nmcli reads back; the numbers drift forever
		value := "disable"
		if *profile.Powersave {
			value = "enable"
		}
		settings = append(settings, setting{key: "802-11-wireless.powersave", value: value})
	}

	switch profile.Security {
	case config.SecurityNone:
		settings = append(settings, setting{key: "802-11-wireless-security.key-mgmt", value: ""})

	case config.SecurityWEP:
		key, err := c.secrets.Get(profile.SecretRef)
		if err != nil {
			return nil, err
		}
		// WEP presents as key-mgmt "none" with a static key. It offers no
		// meaningful confidentiality — see docs/security.md — but it is what
		// some campus networks still require to associate.
		settings = append(settings,
			setting{key: "802-11-wireless-security.key-mgmt", value: "none"},
			setting{key: "802-11-wireless-security.wep-key-type", value: "key"},
			setting{key: "802-11-wireless-security.wep-tx-keyidx", value: "0"},
			setting{key: "802-11-wireless-security.wep-key0", value: key, secret: true},
		)

	case config.SecurityWPAPSK:
		key, err := c.secrets.Get(profile.SecretRef)
		if err != nil {
			return nil, err
		}
		settings = append(settings,
			setting{key: "802-11-wireless-security.key-mgmt", value: "wpa-psk"},
			setting{key: "802-11-wireless-security.psk", value: key, secret: true},
		)

	case config.SecurityWPAEAP:
		// Enterprise authentication needs an identity, an EAP method, and
		// usually a CA certificate — a surface this tool deliberately does not
		// model rather than model badly.
		return nil, fmt.Errorf(
			"converge: profile %q uses enterprise authentication, which must be "+
				"configured by hand with nmcli", profile.Name)
	}

	return settings, nil
}

// uplinkDrift reports which desired settings differ from the live profile.
func (c *Converger) uplinkDrift(ctx context.Context, name string, desired []setting) ([]string, error) {
	var drift []string
	for _, want := range desired {
		// Secrets are never read back for comparison: nmcli would either
		// refuse or print them, and a plan that prints a wireless key defeats
		// the point of keeping them out of the configuration file.
		if want.secret {
			continue
		}
		actual, err := c.connectionField(ctx, name, want.key)
		if err != nil {
			// A property the running NetworkManager does not know about is
			// not drift; skip rather than fail the whole converge.
			continue
		}
		if normaliseValue(actual) != normaliseValue(want.value) {
			drift = append(drift, fmt.Sprintf("%s: %q → %q",
				want.key, normaliseValue(actual), normaliseValue(want.value)))
		}
	}
	return drift, nil
}

// normaliseValue folds the several ways nmcli renders "unset".
func normaliseValue(value string) string {
	value = strings.TrimSpace(value)
	switch value {
	case "--", "(default)", "0 (default)", "-1 (default)":
		return ""
	}
	// Values like "0 (forever)" carry an annotation after the number.
	if index := strings.Index(value, " ("); index > 0 {
		return value[:index]
	}
	return value
}

// applySettings writes properties onto a profile.
func (c *Converger) applySettings(ctx context.Context, name string, settings []setting) error {
	args := []string{"connection", "modify", name}
	for _, item := range settings {
		args = append(args, item.key, item.value)
	}
	_, err := c.nmcli(ctx, args...)
	return err
}

// convergeDownstream ensures the LAN profile serves the configured subnet.
func (c *Converger) convergeDownstream(ctx context.Context, plan *Plan) error {
	name := c.cfg.Downstream.Profile
	resource := "networkmanager/" + name

	existing, err := c.existingConnections(ctx)
	if err != nil {
		return err
	}

	desired := []setting{
		{key: "connection.id", value: name},
		{key: "connection.interface-name", value: c.cfg.Downstream.Interface},
		{key: "connection.autoconnect", value: "yes"},
		{key: "connection.autoconnect-priority", value: "100"},
		// "shared" makes NetworkManager run dnsmasq for DHCP and DNS and
		// install the masquerade rule, which is why this package does not
		// manage any of those directly.
		{key: "ipv4.method", value: "shared"},
		{key: "ipv4.addresses", value: c.cfg.Downstream.CIDR},
		// The LAN must never become the default route.
		{key: "ipv4.never-default", value: "yes"},
		{key: "ipv6.method", value: "disabled"},
	}

	if _, present := existing[name]; !present {
		change := plan.add(Change{
			Resource: resource,
			Action:   ActionCreate,
			Detail: fmt.Sprintf("serve %s on %s",
				c.cfg.Downstream.CIDR, c.cfg.Downstream.Interface),
		})
		if c.DryRun {
			return nil
		}
		_, err := c.nmcli(ctx, "connection", "add", "type", "ethernet",
			"con-name", name, "ifname", c.cfg.Downstream.Interface)
		if err != nil {
			change.Err = err
			return nil
		}
		if err := c.applySettings(ctx, name, desired); err != nil {
			change.Err = err
			return nil
		}
		change.Applied = true
		return nil
	}

	drift, err := c.uplinkDrift(ctx, name, desired)
	if err != nil {
		return err
	}
	if len(drift) == 0 {
		plan.add(Change{Resource: resource, Action: ActionNoop})
		return nil
	}

	change := plan.add(Change{
		Resource: resource,
		Action:   ActionUpdate,
		Detail:   strings.Join(drift, ", "),
	})
	if c.DryRun {
		return nil
	}
	if err := c.applySettings(ctx, name, desired); err != nil {
		change.Err = err
		return nil
	}
	change.Applied = true
	return nil
}
