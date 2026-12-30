package network_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"

	"github.com/itsKontra/ddash/components/adguard-api/adguardapipb"
	"github.com/itsKontra/ddash/components/network"
	"github.com/itsKontra/ddash/components/network/networkpb"
	"github.com/itsKontra/ddash/components/pfsense-api/pfsenseapipb"
	"github.com/itsKontra/ddash/sdk/sdktest"
)

const laptop = "02:5e:00:00:10:02" // Adopted at .21, in VPN_BYPASS

// laptopGone is the home leases once the laptop holds none.
func laptopGone() []*pfsenseapipb.Lease {
	return slices.DeleteFunc(homeLeases(), func(l *pfsenseapipb.Lease) bool { return l.GetMac() == laptop })
}

func TestRemoveDeletesTheReservationAndLeavesNothingOnTheAddress(t *testing.T) {
	fw := &firewall{leases: laptopGone()}
	ag := &adguard{clients: []*adguardapipb.Client{{Name: "Work laptop", Ids: []string{"198.18.1.21"}}}}
	_, c := startWithAdGuard(t, fw, ag)
	devices(t, c) // cached now

	if _, err := c.RemoveDevice(t.Context(), &networkpb.RemoveDeviceRequest{Mac: strings.ToUpper(laptop)}); err != nil {
		t.Fatal(err)
	}

	want := []proto.Message{
		&pfsenseapipb.DeleteStaticMappingRequest{Interface: "lan", Mac: laptop},
		&pfsenseapipb.MoveAliasAddressRequest{Address: "198.18.1.21", From: []string{"VPN_BYPASS"}},
	}
	if diff := cmp.Diff(want, fw.written(), protocmp.Transform()); diff != "" {
		t.Errorf("writes (-want +got):\n%s", diff)
	}
	if calls := ag.setCalls(); len(calls) != 1 || calls[0].GetIp() != "198.18.1.21" || !calls[0].GetEnabled() {
		t.Errorf("AdGuard calls = %v, want ad-blocking on for .21", calls)
	}
	for _, d := range devices(t, c).GetDevices() {
		if d.GetMac() == laptop {
			t.Errorf("ListDevices after the removal has %v", d)
		}
	}
}

func TestRemoveWritesOnlyTheReservationWhenNothingElseIsSet(t *testing.T) {
	fw := &firewall{leases: homeLeases()}
	ag := &adguard{}
	_, c := startWithAdGuard(t, fw, ag)

	if _, err := c.RemoveDevice(t.Context(), &networkpb.RemoveDeviceRequest{Mac: "02:5e:00:00:10:03"}); err != nil {
		t.Fatal(err)
	}

	want := []proto.Message{&pfsenseapipb.DeleteStaticMappingRequest{Interface: "lan", Mac: "02:5e:00:00:10:03"}}
	if diff := cmp.Diff(want, fw.written(), protocmp.Transform()); diff != "" {
		t.Errorf("writes (-want +got):\n%s", diff)
	}
	if calls := ag.setCalls(); len(calls) != 0 {
		t.Errorf("AdGuard calls = %v, want none", calls)
	}
}

func TestRemoveRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, mac string
		code      codes.Code
		says      string
	}{
		{"New Device", "02:5e:00:00:20:01", codes.FailedPrecondition, "New Device"},
		{"no Device", "02:5e:00:00:99:99", codes.NotFound, "02:5e:00:00:99:99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fw := &firewall{leases: homeLeases()}
			_, c := start(t, fw)

			_, err := c.RemoveDevice(t.Context(), &networkpb.RemoveDeviceRequest{Mac: tc.mac})

			if status.Code(err) != tc.code || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("Remove = %v, want %v saying %q", err, tc.code, tc.says)
			}
			if w := fw.written(); len(w) != 0 {
				t.Errorf("writes = %v, want none", w)
			}
		})
	}
}

// refusing is the firewall refusing some writes and answering the rest.
type refusing struct {
	*firewall
	deleting, moving error
}

func (r refusing) DeleteStaticMapping(ctx context.Context, req *pfsenseapipb.DeleteStaticMappingRequest, o ...grpc.CallOption) (*pfsenseapipb.DeleteStaticMappingResponse, error) {
	if r.deleting != nil {
		return nil, r.deleting
	}
	return r.firewall.DeleteStaticMapping(ctx, req, o...)
}

func (r refusing) MoveAliasAddress(ctx context.Context, req *pfsenseapipb.MoveAliasAddressRequest, o ...grpc.CallOption) (*pfsenseapipb.MoveAliasAddressResponse, error) {
	if r.moving != nil {
		return nil, r.moving
	}
	return r.firewall.MoveAliasAddress(ctx, req, o...)
}

// startRefusing starts network on r, with a No Internet alias holding the
// laptop.
func startRefusing(t *testing.T, r refusing) networkpb.NetworkServiceClient {
	r.aliases = append(homeAliases(), &pfsenseapipb.Alias{Name: "NO_INTERNET", Type: "host", Addresses: []string{"198.18.1.21"}, Details: []string{"Work laptop"}})
	h := sdktest.New(t, network.Definition(),
		sdktest.WithClient[pfsenseapipb.PfsenseApiServiceClient](r),
		sdktest.WithClient[adguardapipb.AdguardApiServiceClient](&adguard{}))
	cfg := homeConfig()
	cfg.BlockAlias = "NO_INTERNET"
	h.MustStart(cfg)
	return networkpb.NewNetworkServiceClient(h.Conn)
}

func TestARefusedRemoveKeepsANoInternetDeviceBlocked(t *testing.T) {
	fw := &firewall{leases: homeLeases()}
	c := startRefusing(t, refusing{firewall: fw, deleting: status.Error(codes.PermissionDenied, "pfSense answered 403")})

	_, err := c.RemoveDevice(t.Context(), &networkpb.RemoveDeviceRequest{Mac: laptop})

	if status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "403") {
		t.Errorf("Remove = %v, want pfsense-api's PermissionDenied", err)
	}
	if w := fw.written(); len(w) != 0 {
		t.Errorf("writes = %v, want none", w)
	}
	if d := listed(t, c, laptop); d.GetInternetPath() != noInternet || !d.GetAdopted() {
		t.Errorf("Device = %v, want still Adopted and No Internet", d)
	}
}

func TestRemoveSaysWhatItLeftOnTheAddress(t *testing.T) {
	fw := &firewall{leases: homeLeases()}
	c := startRefusing(t, refusing{firewall: fw, moving: status.Error(codes.Unavailable, "pfSense unreachable")})

	_, err := c.RemoveDevice(t.Context(), &networkpb.RemoveDeviceRequest{Mac: laptop})

	for _, says := range []string{"Work laptop is removed", "198.18.1.21", "VPN_BYPASS and NO_INTERNET", "pfSense unreachable"} {
		if status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), says) {
			t.Errorf("Remove = %v, want Unavailable saying %q", err, says)
		}
	}
	if d := listed(t, c, laptop); d.GetAdopted() {
		t.Errorf("Device = %v, want no longer Adopted", d)
	}
}
