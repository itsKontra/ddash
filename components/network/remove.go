package network

import (
	"context"
	"net/netip"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/itsKontra/ddash/components/adguard-api/adguardapipb"
	"github.com/itsKontra/ddash/components/network/networkpb"
	"github.com/itsKontra/ddash/components/pfsense-api/pfsenseapipb"
)

// RemoveDevice deletes the static mapping first: refused (e.g. an API key
// without the privilege), a No Internet Device keeps its block.
func (c *component) RemoveDevice(ctx context.Context, req *networkpb.RemoveDeviceRequest) (*networkpb.RemoveDeviceResponse, error) {
	s, err := c.readSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	mac := strings.ToLower(req.GetMac())
	d := find(s.list.GetDevices(), mac)
	switch {
	case d == nil:
		return nil, status.Errorf(codes.NotFound, "no Device has the MAC %s", mac)
	case !d.GetAdopted():
		return nil, status.Errorf(codes.FailedPrecondition, "%s is a New Device with no reservation to remove", nameOrMAC(d))
	}
	if _, err := c.pfsense.DeleteStaticMapping(ctx, &pfsenseapipb.DeleteStaticMappingRequest{Interface: d.GetReservation().GetInterface(), Mac: mac}); err != nil {
		return nil, err
	}
	defer c.devices.Invalidate()

	ip, err := netip.ParseAddr(d.GetIp())
	if err != nil {
		return &networkpb.RemoveDeviceResponse{}, nil // no address, so nothing is left on it
	}
	var left []string
	move := &pfsenseapipb.MoveAliasAddressRequest{Address: ip.String()}
	for _, name := range []string{c.bypassAlias, c.blockAlias} {
		if name == "" {
			continue
		}
		if own, _ := membership(s.aliases, name, ip); own != "" {
			move.From = append(move.From, name)
		}
	}
	if len(move.GetFrom()) > 0 {
		if _, err := c.pfsense.MoveAliasAddress(ctx, move); err != nil {
			left = append(left, "it may still be in "+strings.Join(move.GetFrom(), " and ")+" ("+status.Convert(err).Message()+")")
		}
	}
	if s.list.GetAdguardError() != "" {
		left = append(left, "its ad-blocking may still be off ("+s.list.GetAdguardError()+")")
	} else if d.GetAdBlockingOff() {
		if _, err := c.adguard.SetClientFiltering(ctx, &adguardapipb.SetClientFilteringRequest{Ip: d.GetIp(), Name: nameOrMAC(d), Enabled: true}); err != nil {
			left = append(left, "its ad-blocking may still be off ("+status.Convert(err).Message()+")")
		}
	}
	if len(left) > 0 {
		return nil, status.Errorf(codes.Unavailable, "%s is removed, but clean up its address %s by hand: %s", nameOrMAC(d), ip, strings.Join(left, "; "))
	}
	return &networkpb.RemoveDeviceResponse{}, nil
}
