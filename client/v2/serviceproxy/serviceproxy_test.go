package serviceproxy

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpc_testing "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestForwardingRequiresCaller(t *testing.T) {
	proxy := NewServiceProxy()
	service := grpc_testing.TestService_ServiceDesc.ServiceName
	if err := proxy.AddConn(service, nil); err != nil {
		t.Fatal(err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer incoming-only"))
	method := grpc_testing.TestService_UnaryCall_FullMethodName
	_, err := proxy.ForwardUnaryRequest(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method})
	if status.Code(err) != codes.Unauthenticated {
		t.Errorf("unary forwarding returned %v", err)
	}
	streamInfo := &grpc.StreamServerInfo{FullMethod: method}
	if err := proxy.ForwardServerStreamRequest(ctx, nil, streamInfo); status.Code(err) != codes.Unauthenticated {
		t.Errorf("server stream forwarding returned %v", err)
	}
	if err := proxy.ForwardClientStreamRequest(ctx, nil, streamInfo); status.Code(err) != codes.Unauthenticated {
		t.Errorf("client stream forwarding returned %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, method, nil)
	req.Header.Set("Authorization", "Bearer incoming-only")
	recorder := httptest.NewRecorder()
	proxy.ForwardRestRequest(recorder, req)
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("REST forwarding returned %d", recorder.Code)
	}
}

func TestForwardingConnCallerPolicy(t *testing.T) {
	proxy := NewServiceProxy()
	service := grpc_testing.TestService_ServiceDesc.ServiceName
	if err := proxy.AddConn(service, nil); err != nil {
		t.Fatal(err)
	}
	if err := proxy.AddConn(service, nil, WithAlias("worker"), WithServiceIdentity()); err != nil {
		t.Fatal(err)
	}

	token := "header." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"user"}`)) + ".signature"
	cases := []struct {
		name, alias, key, value string
		want                    codes.Code
	}{
		{"missing caller", "default", "", "", codes.Unauthenticated},
		{"service identity enabled", "worker", "", "", codes.OK},
		{"transport metadata only", "default", "x-serverless-authorization", token, codes.Unauthenticated},
		{"malformed caller token", "default", "x-alis-forwarded-authorization", "a.b.c", codes.Unauthenticated},
		{"forwarded token", "default", "x-alis-forwarded-authorization", token, codes.OK},
		{"authorization token", "default", "authorization", "Bearer " + token, codes.OK},
		{"forwarded identity", "default", "x-alis-identity", `{"sub":"user"}`, codes.OK},
		{"empty forwarded identity", "default", "x-alis-identity", `{}`, codes.Unauthenticated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.key != "" {
				ctx = metadata.AppendToOutgoingContext(ctx, tc.key, tc.value)
			}
			if _, err := proxy.forwardingConn(ctx, service, tc.alias); status.Code(err) != tc.want {
				t.Errorf("got %v, want %s", err, tc.want)
			}
		})
	}

	if err := proxy.AddConn(service, nil, WithAlias("worker")); err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.forwardingConn(context.Background(), service, "worker"); status.Code(err) != codes.Unauthenticated {
		t.Errorf("re-registered connection returned %v", err)
	}
}
