package hcn

import (
	"encoding/json/v2"
	"net/netip"
	"testing"
)

func TestFreeSubnetAvoidsWhatTheHostUses(t *testing.T) {
	for _, tc := range []struct {
		name string
		used []string
		want string
	}{
		{"nothing used", nil, "172.31.250.0/24"},
		{"default routes claim nothing", []string{"0.0.0.0/0", "0.0.0.0/1", "128.0.0.0/1"}, "172.31.250.0/24"},
		{"an address in it", []string{"172.31.250.7/32"}, "172.31.240.0/24"},
		{"a wider network", []string{"172.31.0.0/16"}, "172.30.250.0/24"},
		{"a VPN over 172.16/12", []string{"172.16.0.0/12"}, "10.254.250.0/24"},
		{"a VPN over 172.16/12 and 10/8", []string{"172.16.0.0/12", "10.0.0.0/8", "192.168.68.0/22"}, "192.168.250.0/24"},
		{"IPv6 routes", []string{"fe80::/64"}, "172.31.250.0/24"},
	} {
		var used []netip.Prefix
		for _, u := range tc.used {
			used = append(used, netip.MustParsePrefix(u))
		}
		if got, err := FreeSubnet(used); err != nil || got.String() != tc.want {
			t.Errorf("%s: FreeSubnet = %v, %v, want %s", tc.name, got, err, tc.want)
		}
	}
	all := []netip.Prefix{netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.168.0.0/16")}
	if got, err := FreeSubnet(all); err == nil {
		t.Errorf("with every private range used: %v, want an error", got)
	}
}

func TestTheNATNetworkServesDHCPAndDNSFromItsFirstAddress(t *testing.T) {
	b, err := json.Marshal(NATNetwork("glov test", netip.MustParsePrefix("172.31.250.0/24")), json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"Flags":3,"IsolateSwitch":true,"Name":"glov test","Subnets":[{"AddressPrefix":"172.31.250.0/24","GatewayAddress":"172.31.250.1",` +
		`"IpSubnets":[{"Flags":3,"IpAddressPrefix":"172.31.250.0/24","ObjectType":6}],"ObjectType":5}],"Type":"ICS"}`
	if string(b) != want {
		t.Fatalf("document = %s\nwant %s", b, want)
	}
}

func TestTheEndpointIsOnItsNetwork(t *testing.T) {
	b, err := json.Marshal(NATEndpoint("vm", "net", "00-15-5D-01-02-03"), json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"HostComputeNetwork":"net","MacAddress":"00-15-5D-01-02-03","Name":"vm","SchemaVersion":{"Major":2,"Minor":0}}`; string(b) != want {
		t.Fatalf("document = %s\nwant %s", b, want)
	}
}

func TestSubnetReadsWhatHCNReports(t *testing.T) {
	var n Network
	const doc = `{"ID":"a","Name":"glov 1","Type":"ICS","Ipams":[{"Subnets":[{"IpAddressPrefix":"172.31.230.0/24","IpSubnets":[{"Flags":3}]}]}],"Flags":43}`
	if err := json.Unmarshal([]byte(doc), &n); err != nil {
		t.Fatal(err)
	}
	if got := n.Subnet().String(); got != "172.31.230.0/24" {
		t.Fatalf("Subnet = %s", got)
	}
	if (Network{}).Subnet().IsValid() {
		t.Fatal("a network without a subnet has a valid one")
	}
}
