package server

import (
	"context"
	"testing"

	"github.com/app-net-interface/awi-infra-guard/grpc/config"
	pb "github.com/app-net-interface/awi-infra-guard/grpc/go/infrapb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestIndexOnlyInterceptor(t *testing.T) {
	read := pb.CloudProviderService_GetVPCIndex_FullMethodName
	check := scopedInventoryInterceptor([]config.Provider{{Name: "gcp", AccountID: "approved"}}, false)
	for _, tc := range []struct {
		name, method, provider, account string
		code                            codes.Code
	}{
		{"configured project", read, "GCP", "approved", codes.OK},
		{"different project", read, "GCP", "different", codes.PermissionDenied},
		{"missing project", read, "GCP", "", codes.PermissionDenied},
		{"unconfigured provider", read, "Azure", "approved", codes.PermissionDenied},
		{"different RPC", pb.CloudProviderService_ListVPC_FullMethodName, "GCP", "approved", codes.Unimplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			req := &pb.GetVPCIndexRequest{Provider: tc.provider, AccountId: tc.account}
			_, err := check(context.Background(), req, &grpc.UnaryServerInfo{FullMethod: tc.method}, func(context.Context, interface{}) (interface{}, error) {
				called = true
				return &pb.GetVPCIndexResponse{}, nil
			})
			if status.Code(err) != tc.code || called != (tc.code == codes.OK) {
				t.Fatalf("code = %s, called = %t, want code %s", status.Code(err), called, tc.code)
			}
		})
	}
}
