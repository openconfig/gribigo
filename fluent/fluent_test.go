// Copyright 2021 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package fluent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/openconfig/gribigo/device"
	"github.com/openconfig/gribigo/rib"
	"github.com/openconfig/gribigo/server"
	"github.com/openconfig/gribigo/testcommon"
	"github.com/openconfig/testt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/testing/protocmp"

	aftpb "github.com/openconfig/gribi/v1/proto/gribi_aft"
	enums "github.com/openconfig/gribi/v1/proto/gribi_aft/enums"
	spb "github.com/openconfig/gribi/v1/proto/service"
	wpb "github.com/openconfig/ygot/proto/ywrapper"
)

// skipVerifyDialOpt returns a gRPC dial option that disables server TLS
// certificate verification for unit tests using self-signed fixtures.
func skipVerifyDialOpt() grpc.DialOption {
	return grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		InsecureSkipVerify: true,
	}))
}

func TestGRIBIClient(t *testing.T) {
	tests := []struct {
		desc string
		// inFn defines a test case which takes the argument of a gRIBI server's
		// address and returns an error if the function fails.
		//
		// The function could be externally defined (i.e., this could call a library
		// of functional tests for gRIBI to test the fake server, and ensure that the
		// Fluent API works as expected).
		inFn         func(string, testing.TB)
		wantFatalMsg string
		wantErrorMsg string
	}{{
		desc: "simple connection between client and server",
		inFn: func(addr string, t testing.TB) {
			c := NewClient()
			c.Connection().WithTarget(addr).WithDialOptions(skipVerifyDialOpt())
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			c.Start(ctx, t)
			c.Stop(t)
		},
	}, {
		desc: "simple connection to invalid server",
		inFn: func(_ string, t testing.TB) {
			c := NewClient()
			c.Connection().WithTarget("http\r://foo.com/")
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			c.Start(ctx, t)
			c.Stop(t)
		},
		wantFatalMsg: "cannot dial target",
	}, {
		desc: "unsuccessful connection - check converges",
		inFn: func(addr string, t testing.TB) {
			c := NewClient()
			c.Connection().WithTarget(addr).WithDialOptions(skipVerifyDialOpt()).WithRedundancyMode(AllPrimaryClients)
			c.Start(context.Background(), t)
			c.StartSending(context.Background(), t)
			// NB: we discard the error here, this test case is just to check we are
			// marked converged.
			c.Await(context.Background(), t)
			c.Stop(t)
		},
	}, {
		desc: "write basic IPv4 entry",
		inFn: func(addr string, t testing.TB) {
			c := NewClient()
			c.Connection().WithTarget(addr).WithDialOptions(skipVerifyDialOpt()).WithRedundancyMode(ElectedPrimaryClient).WithInitialElectionID(0, 1).WithPersistence()
			c.Start(context.Background(), t)
			c.Modify().AddEntry(t, NextHopEntry().WithNetworkInstance(server.DefaultNetworkInstanceName).WithIndex(1).WithIPAddress("2.2.2.2"))
			c.Modify().AddEntry(t, NextHopGroupEntry().WithNetworkInstance(server.DefaultNetworkInstanceName).WithID(1).AddNextHop(1, 1))
			c.Modify().AddEntry(t, IPv4Entry().WithPrefix("1.1.1.1/32").WithNetworkInstance(server.DefaultNetworkInstanceName).WithNextHopGroup(1))
			c.StartSending(context.Background(), t)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			c.Await(ctx, t)

			for _, op := range c.Status(t).Results {
				if op.ProgrammingResult == spb.AFTResult_FAILED {
					t.Errorf("got unexpected failed programming, %v", op)
				}
			}

			c.Stop(t)
		},
	}, {
		desc: "remove basic next-hop",
		inFn: func(addr string, t testing.TB) {
			c := NewClient()
			c.Connection().WithTarget(addr).WithDialOptions(skipVerifyDialOpt()).WithRedundancyMode(ElectedPrimaryClient).WithInitialElectionID(0, 1).WithPersistence()
			c.Start(context.Background(), t)
			nh := NextHopEntry().WithNetworkInstance(server.DefaultNetworkInstanceName).WithIndex(1).WithIPAddress("1.1.1.1")
			c.Modify().AddEntry(t, nh)
			c.Modify().DeleteEntry(t, nh)
			c.StartSending(context.Background(), t)

			// NB: we don't actually check any of the return values here, we
			// just check that we are marked converged.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c.Await(ctx, t)

			s := c.Status(t)
			if len(s.SendErrs) != 0 || len(s.ReadErrs) != 0 {
				t.Fatalf("got unexpected errors, %+v", s)
			}

			for _, op := range s.Results {
				if op.ProgrammingResult == spb.AFTResult_FAILED {
					t.Errorf("got unexpected failed programming, %v", op)
				}
			}

			c.Stop(t)
		},
	}, {
		desc: "default TLS verification rejects untrusted server certificate",
		inFn: func(addr string, t testing.TB) {
			c := NewClient()
			c.Connection().WithTarget(addr)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			c.Start(ctx, t)
			defer c.Stop(t)
			if _, err := c.Get().WithNetworkInstance(server.DefaultNetworkInstanceName).WithAFT(AllAFTs).Send(); err == nil {
				t.Fatalf("Get().Send(): got nil error against untrusted server certificate, want TLS verification error")
			}
		},
	}, {
		desc: "cannot specify dial options when using a stub",
		inFn: func(_ string, t testing.TB) {
			c := NewClient()
			c.Connection().WithStub(spb.NewGRIBIClient(nil)).WithDialOptions(skipVerifyDialOpt())
			c.Start(context.Background(), t)
		},
		wantFatalMsg: "cannot specify dial options when using a stub",
	}}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			creds, err := device.TLSCredsFromFile(testcommon.TLSCreds())
			if err != nil {
				t.Fatalf("cannot load credentials, got err: %v", err)
			}

			d, err := device.New(ctx, creds)
			if err != nil {
				t.Fatalf("cannot start server, %v", err)
			}

			if tt.wantFatalMsg != "" {
				if got := testt.ExpectFatal(t, func(t testing.TB) {
					tt.inFn(d.GRIBIAddr(), t)
				}); !strings.Contains(got, tt.wantFatalMsg) {
					t.Fatalf("did not get expected fatal error, got: %s, want: %s", got, tt.wantFatalMsg)
				}
				return
			}

			if tt.wantErrorMsg != "" {
				if got := testt.ExpectError(t, func(t testing.TB) {
					tt.inFn(d.GRIBIAddr(), t)
				}); !strings.Contains(strings.Join(got, " "), tt.wantErrorMsg) {
					t.Fatalf("did not get expected error, got: %s, want: %s", got, tt.wantErrorMsg)
				}
			}

			// Any unexpected error will be caught by being called directly on t from the fluent library.
			tt.inFn(d.GRIBIAddr(), t)
		})
	}
}

func TestEntry(t *testing.T) {
	tests := []struct {
		desc           string
		in             GRIBIEntry
		wantOpProto    *spb.AFTOperation
		wantEntryProto *spb.AFTEntry
		wantOpErr      bool
		wantEntryErr   bool
	}{{
		desc: "prefix populated only",
		in:   IPv4Entry().WithPrefix("1.1.1.1/32"),
		wantOpProto: &spb.AFTOperation{
			Entry: &spb.AFTOperation_Ipv4{
				Ipv4: &aftpb.Afts_Ipv4EntryKey{
					Prefix:    "1.1.1.1/32",
					Ipv4Entry: &aftpb.Afts_Ipv4Entry{},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			Entry: &spb.AFTEntry_Ipv4{
				Ipv4: &aftpb.Afts_Ipv4EntryKey{
					Prefix:    "1.1.1.1/32",
					Ipv4Entry: &aftpb.Afts_Ipv4Entry{},
				},
			},
		},
	}, {
		desc: "prefix, nhg, ni",
		in:   IPv4Entry().WithPrefix("1.1.1.1/32").WithNetworkInstance("DEFAULT").WithNextHopGroup(42),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_Ipv4{
				Ipv4: &aftpb.Afts_Ipv4EntryKey{
					Prefix: "1.1.1.1/32",
					Ipv4Entry: &aftpb.Afts_Ipv4Entry{
						NextHopGroup: &wpb.UintValue{
							Value: 42,
						},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_Ipv4{
				Ipv4: &aftpb.Afts_Ipv4EntryKey{
					Prefix: "1.1.1.1/32",
					Ipv4Entry: &aftpb.Afts_Ipv4Entry{
						NextHopGroup: &wpb.UintValue{
							Value: 42,
						},
					},
				},
			},
		},
	}, {
		desc: "next-hop-group",
		in:   NextHopGroupEntry().WithID(42).WithNetworkInstance("DEFAULT").AddNextHop(1, 32).AddNextHop(2, 16),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_NextHopGroup{
				NextHopGroup: &aftpb.Afts_NextHopGroupKey{
					Id: 42,
					NextHopGroup: &aftpb.Afts_NextHopGroup{
						NextHop: []*aftpb.Afts_NextHopGroup_NextHopKey{{
							Index: 1,
							NextHop: &aftpb.Afts_NextHopGroup_NextHop{
								Weight: &wpb.UintValue{Value: 32},
							},
						}, {
							Index: 2,
							NextHop: &aftpb.Afts_NextHopGroup_NextHop{
								Weight: &wpb.UintValue{Value: 16},
							},
						}},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_NextHopGroup{
				NextHopGroup: &aftpb.Afts_NextHopGroupKey{
					Id: 42,
					NextHopGroup: &aftpb.Afts_NextHopGroup{
						NextHop: []*aftpb.Afts_NextHopGroup_NextHopKey{{
							Index: 1,
							NextHop: &aftpb.Afts_NextHopGroup_NextHop{
								Weight: &wpb.UintValue{Value: 32},
							},
						}, {
							Index: 2,
							NextHop: &aftpb.Afts_NextHopGroup_NextHop{
								Weight: &wpb.UintValue{Value: 16},
							},
						}},
					},
				},
			},
		},
	}, {
		desc: "next-hop",
		in: NextHopEntry().
			WithNetworkInstance("DEFAULT").WithIndex(1).
			WithIPAddress("198.51.100.1").
			WithSubinterfaceRef("Ethernet5/2", 1982).
			WithMacAddress("12:34:56:78:9a:bc").
			WithIPinIP("192.0.2.111", "192.0.2.222"),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						IpAddress: &wpb.StringValue{Value: "198.51.100.1"},
						InterfaceRef: &aftpb.Afts_NextHop_InterfaceRef{
							Interface:    &wpb.StringValue{Value: "Ethernet5/2"},
							Subinterface: &wpb.UintValue{Value: 1982},
						},
						MacAddress: &wpb.StringValue{Value: "12:34:56:78:9a:bc"},
						IpInIp: &aftpb.Afts_NextHop_IpInIp{
							SrcIp: &wpb.StringValue{Value: "192.0.2.111"},
							DstIp: &wpb.StringValue{Value: "192.0.2.222"},
						},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						IpAddress: &wpb.StringValue{Value: "198.51.100.1"},
						InterfaceRef: &aftpb.Afts_NextHop_InterfaceRef{
							Interface:    &wpb.StringValue{Value: "Ethernet5/2"},
							Subinterface: &wpb.UintValue{Value: 1982},
						},
						MacAddress: &wpb.StringValue{Value: "12:34:56:78:9a:bc"},
						IpInIp: &aftpb.Afts_NextHop_IpInIp{
							SrcIp: &wpb.StringValue{Value: "192.0.2.111"},
							DstIp: &wpb.StringValue{Value: "192.0.2.222"},
						},
					},
				},
			},
		},
	}, {
		desc: "next-hop interface only",
		in: NextHopEntry().
			WithNetworkInstance("DEFAULT").WithIndex(1).
			WithInterfaceRef("Ethernet5/2"),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						InterfaceRef: &aftpb.Afts_NextHop_InterfaceRef{
							Interface: &wpb.StringValue{Value: "Ethernet5/2"},
						},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						InterfaceRef: &aftpb.Afts_NextHop_InterfaceRef{
							Interface: &wpb.StringValue{Value: "Ethernet5/2"},
						},
					},
				},
			},
		},
	}, {
		desc: "nhg with a backup",
		in:   NextHopGroupEntry().WithID(42).WithBackupNHG(84),
		wantOpProto: &spb.AFTOperation{
			Entry: &spb.AFTOperation_NextHopGroup{
				NextHopGroup: &aftpb.Afts_NextHopGroupKey{
					Id: 42,
					NextHopGroup: &aftpb.Afts_NextHopGroup{
						BackupNextHopGroup: &wpb.UintValue{Value: 84},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			Entry: &spb.AFTEntry_NextHopGroup{
				NextHopGroup: &aftpb.Afts_NextHopGroupKey{
					Id: 42,
					NextHopGroup: &aftpb.Afts_NextHopGroup{
						BackupNextHopGroup: &wpb.UintValue{Value: 84},
					},
				},
			},
		},
	}, {
		desc: "next-hop with decap",
		in:   NextHopEntry().WithNetworkInstance("DEFAULT").WithIndex(1).WithDecapsulateHeader(IPinIP).WithEncapsulateHeader(IPinIP),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						DecapsulateHeader: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_IPV4,
						EncapsulateHeader: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_IPV4,
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						DecapsulateHeader: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_IPV4,
						EncapsulateHeader: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_IPV4,
					},
				},
			},
		},
	}, {
		desc: "mpls entry",
		in:   LabelEntry().WithNetworkInstance("DEFAULT").WithLabel(42).WithNextHopGroup(1).WithNextHopGroupNetworkInstance("DEFAULT").WithPoppedLabelStack(10, 20),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_Mpls{
				Mpls: &aftpb.Afts_LabelEntryKey{
					Label: &aftpb.Afts_LabelEntryKey_LabelUint64{LabelUint64: 42},
					LabelEntry: &aftpb.Afts_LabelEntry{
						NextHopGroup:                &wpb.UintValue{Value: 1},
						NextHopGroupNetworkInstance: &wpb.StringValue{Value: "DEFAULT"},
						PoppedMplsLabelStack: []*aftpb.Afts_LabelEntry_PoppedMplsLabelStackUnion{
							{PoppedMplsLabelStackUint64: 10},
							{PoppedMplsLabelStackUint64: 20},
						},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_Mpls{
				Mpls: &aftpb.Afts_LabelEntryKey{
					Label: &aftpb.Afts_LabelEntryKey_LabelUint64{LabelUint64: 42},
					LabelEntry: &aftpb.Afts_LabelEntry{
						NextHopGroup:                &wpb.UintValue{Value: 1},
						NextHopGroupNetworkInstance: &wpb.StringValue{Value: "DEFAULT"},
						PoppedMplsLabelStack: []*aftpb.Afts_LabelEntry_PoppedMplsLabelStackUnion{
							{PoppedMplsLabelStackUint64: 10},
							{PoppedMplsLabelStackUint64: 20},
						},
					},
				},
			},
		},
	}, {
		desc: "ipv6 entry",
		in:   IPv6Entry().WithNetworkInstance("DEFAULT").WithPrefix("2001:db8::/42").WithNextHopGroup(1).WithNextHopGroupNetworkInstance("DEFAULT").WithMetadata([]byte{1, 2, 3, 4}),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_Ipv6{
				Ipv6: &aftpb.Afts_Ipv6EntryKey{
					Prefix: "2001:db8::/42",
					Ipv6Entry: &aftpb.Afts_Ipv6Entry{
						NextHopGroup:                &wpb.UintValue{Value: 1},
						NextHopGroupNetworkInstance: &wpb.StringValue{Value: "DEFAULT"},
						EntryMetadata:               &wpb.BytesValue{Value: []byte{1, 2, 3, 4}},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_Ipv6{
				Ipv6: &aftpb.Afts_Ipv6EntryKey{
					Prefix: "2001:db8::/42",
					Ipv6Entry: &aftpb.Afts_Ipv6Entry{
						NextHopGroup:                &wpb.UintValue{Value: 1},
						NextHopGroupNetworkInstance: &wpb.StringValue{Value: "DEFAULT"},
						EntryMetadata:               &wpb.BytesValue{Value: []byte{1, 2, 3, 4}},
					},
				},
			},
		},
	}, {
		desc: "next-hop mpls-over-udpv6",
		in: NextHopEntry().
			WithNetworkInstance("DEFAULT").
			WithIndex(1).
			AddEncapHeader(
				MPLSEncapHeader().WithLabels(10, 20, 30),
				UDPV6EncapHeader().WithDSCP(1000).WithDstIP("2001:db8::1").WithDstUDPPort(1234).WithIPTTL(64).WithSrcIP("2001:db8::2").WithSrcUDPPort(4321),
			),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						EncapHeader: []*aftpb.Afts_NextHop_EncapHeaderKey{
							{
								Index: 1,
								EncapHeader: &aftpb.Afts_NextHop_EncapHeader{
									Type: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_MPLS,
									Mpls: &aftpb.Afts_NextHop_EncapHeader_Mpls{
										MplsLabelStack: []*aftpb.Afts_NextHop_EncapHeader_Mpls_MplsLabelStackUnion{
											{MplsLabelStackUint64: uint64(10)},
											{MplsLabelStackUint64: uint64(20)},
											{MplsLabelStackUint64: uint64(30)},
										},
									},
								},
							},
							{
								Index: 2,
								EncapHeader: &aftpb.Afts_NextHop_EncapHeader{
									Type: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_UDPV6,
									UdpV6: &aftpb.Afts_NextHop_EncapHeader_UdpV6{
										Dscp:       &wpb.UintValue{Value: uint64(1000)},
										DstIp:      &wpb.StringValue{Value: "2001:db8::1"},
										DstUdpPort: &wpb.UintValue{Value: uint64(1234)},
										IpTtl:      &wpb.UintValue{Value: uint64(64)},
										SrcIp:      &wpb.StringValue{Value: "2001:db8::2"},
										SrcUdpPort: &wpb.UintValue{Value: uint64(4321)},
									},
								},
							},
						},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						EncapHeader: []*aftpb.Afts_NextHop_EncapHeaderKey{
							{
								Index: 1,
								EncapHeader: &aftpb.Afts_NextHop_EncapHeader{
									Type: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_MPLS,
									Mpls: &aftpb.Afts_NextHop_EncapHeader_Mpls{
										MplsLabelStack: []*aftpb.Afts_NextHop_EncapHeader_Mpls_MplsLabelStackUnion{
											{MplsLabelStackUint64: uint64(10)},
											{MplsLabelStackUint64: uint64(20)},
											{MplsLabelStackUint64: uint64(30)},
										},
									},
								},
							},
							{
								Index: 2,
								EncapHeader: &aftpb.Afts_NextHop_EncapHeader{
									Type: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_UDPV6,
									UdpV6: &aftpb.Afts_NextHop_EncapHeader_UdpV6{
										Dscp:       &wpb.UintValue{Value: uint64(1000)},
										DstIp:      &wpb.StringValue{Value: "2001:db8::1"},
										DstUdpPort: &wpb.UintValue{Value: uint64(1234)},
										IpTtl:      &wpb.UintValue{Value: uint64(64)},
										SrcIp:      &wpb.StringValue{Value: "2001:db8::2"},
										SrcUdpPort: &wpb.UintValue{Value: uint64(4321)},
									},
								},
							},
						},
					},
				},
			},
		},
	}, {
		desc: "next-hop mpls-over-udpv4",
		in: NextHopEntry().
			WithNetworkInstance("DEFAULT").
			WithIndex(1).
			AddEncapHeader(
				MPLSEncapHeader().WithLabels(100, 200),
				UDPV4EncapHeader().WithDSCP(10).WithDstIP("192.0.2.1").WithDstUDPPort(5678).WithIPTTL(32).WithSrcIP("192.0.2.2").WithSrcUDPPort(8765),
			),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						EncapHeader: []*aftpb.Afts_NextHop_EncapHeaderKey{
							{
								Index: 1,
								EncapHeader: &aftpb.Afts_NextHop_EncapHeader{
									Type: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_MPLS,
									Mpls: &aftpb.Afts_NextHop_EncapHeader_Mpls{
										MplsLabelStack: []*aftpb.Afts_NextHop_EncapHeader_Mpls_MplsLabelStackUnion{
											{MplsLabelStackUint64: uint64(100)},
											{MplsLabelStackUint64: uint64(200)},
										},
									},
								},
							},
							{
								Index: 2,
								EncapHeader: &aftpb.Afts_NextHop_EncapHeader{
									Type: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_UDPV4,
									UdpV4: &aftpb.Afts_NextHop_EncapHeader_UdpV4{
										Dscp:       &wpb.UintValue{Value: uint64(10)},
										DstIp:      &wpb.StringValue{Value: "192.0.2.1"},
										DstUdpPort: &wpb.UintValue{Value: uint64(5678)},
										IpTtl:      &wpb.UintValue{Value: uint64(32)},
										SrcIp:      &wpb.StringValue{Value: "192.0.2.2"},
										SrcUdpPort: &wpb.UintValue{Value: uint64(8765)},
									},
								},
							},
						},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						EncapHeader: []*aftpb.Afts_NextHop_EncapHeaderKey{
							{
								Index: 1,
								EncapHeader: &aftpb.Afts_NextHop_EncapHeader{
									Type: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_MPLS,
									Mpls: &aftpb.Afts_NextHop_EncapHeader_Mpls{
										MplsLabelStack: []*aftpb.Afts_NextHop_EncapHeader_Mpls_MplsLabelStackUnion{
											{MplsLabelStackUint64: uint64(100)},
											{MplsLabelStackUint64: uint64(200)},
										},
									},
								},
							},
							{
								Index: 2,
								EncapHeader: &aftpb.Afts_NextHop_EncapHeader{
									Type: enums.OpenconfigAftTypesEncapsulationHeaderType_OPENCONFIGAFTTYPESENCAPSULATIONHEADERTYPE_UDPV4,
									UdpV4: &aftpb.Afts_NextHop_EncapHeader_UdpV4{
										Dscp:       &wpb.UintValue{Value: uint64(10)},
										DstIp:      &wpb.StringValue{Value: "192.0.2.1"},
										DstUdpPort: &wpb.UintValue{Value: uint64(5678)},
										IpTtl:      &wpb.UintValue{Value: uint64(32)},
										SrcIp:      &wpb.StringValue{Value: "192.0.2.2"},
										SrcUdpPort: &wpb.UintValue{Value: uint64(8765)},
									},
								},
							},
						},
					},
				},
			},
		},
	}, {
		desc: "ipv4 entry with FIB programmed",
		in:   IPv4Entry().WithPrefix("1.1.1.1/32").WithNetworkInstance("DEFAULT").WithNextHopGroup(42).WithProgrammedStatus(InstalledInFIB),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_Ipv4{
				Ipv4: &aftpb.Afts_Ipv4EntryKey{
					Prefix: "1.1.1.1/32",
					Ipv4Entry: &aftpb.Afts_Ipv4Entry{
						NextHopGroup: &wpb.UintValue{Value: 42},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_Ipv4{
				Ipv4: &aftpb.Afts_Ipv4EntryKey{
					Prefix: "1.1.1.1/32",
					Ipv4Entry: &aftpb.Afts_Ipv4Entry{
						NextHopGroup: &wpb.UintValue{Value: 42},
					},
				},
			},
			FibStatus: spb.AFTEntry_PROGRAMMED,
		},
	}, {
		desc: "ipv6 entry with FIB programmed",
		in:   IPv6Entry().WithPrefix("2001:db8::/32").WithNetworkInstance("DEFAULT").WithNextHopGroup(42).WithProgrammedStatus(InstalledInFIB),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_Ipv6{
				Ipv6: &aftpb.Afts_Ipv6EntryKey{
					Prefix: "2001:db8::/32",
					Ipv6Entry: &aftpb.Afts_Ipv6Entry{
						NextHopGroup: &wpb.UintValue{Value: 42},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_Ipv6{
				Ipv6: &aftpb.Afts_Ipv6EntryKey{
					Prefix: "2001:db8::/32",
					Ipv6Entry: &aftpb.Afts_Ipv6Entry{
						NextHopGroup: &wpb.UintValue{Value: 42},
					},
				},
			},
			FibStatus: spb.AFTEntry_PROGRAMMED,
		},
	}, {
		desc: "next-hop entry with FIB programmed",
		in:   NextHopEntry().WithNetworkInstance("DEFAULT").WithIndex(1).WithIPAddress("192.0.2.1").WithProgrammedStatus(InstalledInFIB),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						IpAddress: &wpb.StringValue{Value: "192.0.2.1"},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_NextHop{
				NextHop: &aftpb.Afts_NextHopKey{
					Index: 1,
					NextHop: &aftpb.Afts_NextHop{
						IpAddress: &wpb.StringValue{Value: "192.0.2.1"},
					},
				},
			},
			FibStatus: spb.AFTEntry_PROGRAMMED,
		},
	}, {
		desc: "next-hop-group entry with RIB programmed only leaves FibStatus unset",
		in:   NextHopGroupEntry().WithNetworkInstance("DEFAULT").WithID(1).AddNextHop(1, 1).WithProgrammedStatus(InstalledInRIB),
		wantOpProto: &spb.AFTOperation{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTOperation_NextHopGroup{
				NextHopGroup: &aftpb.Afts_NextHopGroupKey{
					Id: 1,
					NextHopGroup: &aftpb.Afts_NextHopGroup{
						NextHop: []*aftpb.Afts_NextHopGroup_NextHopKey{{
							Index:   1,
							NextHop: &aftpb.Afts_NextHopGroup_NextHop{Weight: &wpb.UintValue{Value: 1}},
						}},
					},
				},
			},
		},
		wantEntryProto: &spb.AFTEntry{
			NetworkInstance: "DEFAULT",
			Entry: &spb.AFTEntry_NextHopGroup{
				NextHopGroup: &aftpb.Afts_NextHopGroupKey{
					Id: 1,
					NextHopGroup: &aftpb.Afts_NextHopGroup{
						NextHop: []*aftpb.Afts_NextHopGroup_NextHopKey{{
							Index:   1,
							NextHop: &aftpb.Afts_NextHopGroup_NextHop{Weight: &wpb.UintValue{Value: 1}},
						}},
					},
				},
			},
		},
	}}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			gotop, err := tt.in.OpProto()
			if (err != nil) != tt.wantOpErr {
				t.Fatalf("did not get expected error for op, got: %v, wantErr? %v", err, tt.wantOpErr)
			}
			if diff := cmp.Diff(gotop, tt.wantOpProto, protocmp.Transform()); diff != "" {
				t.Fatalf("did not get expected Operation proto, diff(-got,+want):\n%s", diff)
			}

			gotent, err := tt.in.EntryProto()
			if (err != nil) != tt.wantEntryErr {
				t.Fatalf("did not get expected error for entry, got: %v, wantErr? %v", err, tt.wantEntryErr)
			}
			if diff := cmp.Diff(gotent, tt.wantEntryProto, protocmp.Transform()); diff != "" {
				t.Fatalf("did not get expected Entry proto, diff(-got,+want)\n%s", diff)
			}
		})
	}
}

func TestEntriesToModifyRequest(t *testing.T) {
	tests := []struct {
		desc              string
		inClient          *GRIBIClient
		inOp              spb.AFTOperation_Operation
		inEntries         []GRIBIEntry
		wantModifyRequest *spb.ModifyRequest
		wantErr           bool
	}{{
		desc: "one ipv4 entry",
		inOp: spb.AFTOperation_ADD,
		inEntries: []GRIBIEntry{
			IPv4Entry().WithPrefix("1.1.1.1/32").WithNextHopGroup(42),
		},
		wantModifyRequest: &spb.ModifyRequest{
			Operation: []*spb.AFTOperation{{
				Id: 1,
				Op: spb.AFTOperation_ADD,
				Entry: &spb.AFTOperation_Ipv4{
					Ipv4: &aftpb.Afts_Ipv4EntryKey{
						Prefix: "1.1.1.1/32",
						Ipv4Entry: &aftpb.Afts_Ipv4Entry{
							NextHopGroup: &wpb.UintValue{
								Value: 42,
							},
						},
					},
				},
			}},
		},
	}, {
		desc: "multiple entries",
		inOp: spb.AFTOperation_ADD,
		inEntries: []GRIBIEntry{
			IPv4Entry().WithPrefix("1.1.1.1/32").WithNextHopGroup(42),
			IPv4Entry().WithPrefix("2.2.2.2/32").WithNetworkInstance("TE-VRF").WithNextHopGroup(42),
		},
		wantModifyRequest: &spb.ModifyRequest{
			Operation: []*spb.AFTOperation{{
				Id: 1,
				Op: spb.AFTOperation_ADD,
				Entry: &spb.AFTOperation_Ipv4{
					Ipv4: &aftpb.Afts_Ipv4EntryKey{
						Prefix: "1.1.1.1/32",
						Ipv4Entry: &aftpb.Afts_Ipv4Entry{
							NextHopGroup: &wpb.UintValue{
								Value: 42,
							},
						},
					},
				},
			}, {
				Id:              2,
				Op:              spb.AFTOperation_ADD,
				NetworkInstance: "TE-VRF",
				Entry: &spb.AFTOperation_Ipv4{
					Ipv4: &aftpb.Afts_Ipv4EntryKey{
						Prefix: "2.2.2.2/32",
						Ipv4Entry: &aftpb.Afts_Ipv4Entry{
							NextHopGroup: &wpb.UintValue{
								Value: 42,
							},
						},
					},
				},
			}},
		},
	}, {
		desc: "set election ID",
		inClient: &GRIBIClient{
			connection: &gRIBIConnection{
				redundMode: ElectedPrimaryClient,
			},
			currentElectionID: &spb.Uint128{
				High: 42,
				Low:  42,
			},
		},
		inOp: spb.AFTOperation_ADD,
		inEntries: []GRIBIEntry{
			IPv4Entry().WithPrefix("8.8.4.4/32").WithNextHopGroup(15169),
		},
		wantModifyRequest: &spb.ModifyRequest{
			Operation: []*spb.AFTOperation{{
				Id: 1,
				Op: spb.AFTOperation_ADD,
				ElectionId: &spb.Uint128{
					High: 42,
					Low:  42,
				},
				Entry: &spb.AFTOperation_Ipv4{
					Ipv4: &aftpb.Afts_Ipv4EntryKey{
						Prefix: "8.8.4.4/32",
						Ipv4Entry: &aftpb.Afts_Ipv4Entry{
							NextHopGroup: &wpb.UintValue{
								Value: 15169,
							},
						},
					},
				},
			}},
		},
	}, {
		desc: "one NH entry delete with only index",
		inOp: spb.AFTOperation_DELETE,
		inEntries: []GRIBIEntry{
			NextHopEntry().WithNetworkInstance("DEFAULT").WithIndex(1),
		},
		wantModifyRequest: &spb.ModifyRequest{
			Operation: []*spb.AFTOperation{{
				Id:              1,
				NetworkInstance: "DEFAULT",
				Op:              spb.AFTOperation_DELETE,
				Entry: &spb.AFTOperation_NextHop{
					NextHop: &aftpb.Afts_NextHopKey{
						Index: 1,
					},
				},
			}},
		},
	}}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if tt.inClient == nil {
				tt.inClient = NewClient()
			}
			g := tt.inClient.Modify()
			got, err := g.entriesToModifyRequest(tt.inOp, tt.inEntries)
			if (err != nil) != tt.wantErr {
				t.Fatalf("did not get expected error, got: %v, wantErr? %v", got, tt.wantErr)
			}
			if diff := cmp.Diff(got, tt.wantModifyRequest, protocmp.Transform()); diff != "" {
				t.Fatalf("did not get expected ModifyRequest, diff(-got,+want):\n%s", diff)
			}
		})
	}
}

func TestModifyError(t *testing.T) {
	tests := []struct {
		desc       string
		in         *modifyError
		wantError  *modifyError
		wantStatus *status.Status
	}{{
		desc: "error with code",
		in:   ModifyError().WithCode(codes.InvalidArgument).WithReason(UnsupportedParameters),
		wantError: &modifyError{
			Reason: spb.ModifyRPCErrorDetails_UNSUPPORTED_PARAMS,
			Code:   codes.InvalidArgument,
		},
		wantStatus: func() *status.Status {
			s, _ := status.New(codes.InvalidArgument, "").WithDetails(&spb.ModifyRPCErrorDetails{
				Reason: spb.ModifyRPCErrorDetails_UNSUPPORTED_PARAMS,
			})
			return s
		}(),
	}}

	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			if diff := cmp.Diff(tt.in, tt.wantError, cmp.AllowUnexported()); diff != "" {
				t.Fatalf("did not get expected internal error, diff(-got,+want):\n%s", diff)
			}
			if diff := cmp.Diff(tt.in.AsStatus(t), tt.wantStatus, cmpopts.IgnoreUnexported(status.Status{})); diff != "" {
				t.Fatalf("did not get expected status.proto, diff(-got,+want):\n%s", diff)
			}
		})
	}
}

// TestGRIBIClientVerifiedTLS verifies that WithDialOptions succeeds when a
// custom root CA pool validates the server's 127.0.0.1 IP SAN certificate.
func TestGRIBIClientVerifiedTLS(t *testing.T) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey(): got unexpected error: %v", err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "gribigo-fluent-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("x509.CreateCertificate(CA): got unexpected error: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("x509.ParseCertificate(CA): got unexpected error: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey(server): got unexpected error: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "gribigo-fluent-test-server"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("x509.CreateCertificate(server): got unexpected error: %v", err)
	}

	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{srvDER},
			PrivateKey:  srvKey,
		}},
	})))
	s, err := server.NewFake(server.DisableRIBCheckFn())
	if err != nil {
		t.Fatalf("server.NewFake(): got unexpected error: %v", err)
	}
	s.InjectRIB(rib.New(server.DefaultNetworkInstanceName, rib.DisableRIBCheckFn()))
	spb.RegisterGRIBIServer(srv, s)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(): got unexpected error: %v", err)
	}
	go srv.Serve(lis)
	defer srv.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c := NewClient()
	c.Connection().WithTarget(lis.Addr().String()).WithDialOptions(
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: pool})),
	)
	c.Start(ctx, t)
	defer c.Stop(t)

	if _, err := c.Get().WithNetworkInstance(server.DefaultNetworkInstanceName).WithAFT(AllAFTs).Send(); err != nil {
		t.Fatalf("Get().Send(): got unexpected error over verified TLS: %v", err)
	}
}
