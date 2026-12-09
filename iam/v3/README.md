
# go.alis.build/iam/v3

This module provides packages for handling authentication (AuthN) and authorization (AuthZ) across services. It is designed around a shared `auth.Identity` model that makes it easy to pass authenticated contexts between clients, HTTP/gRPC middlewares, and authorization checks.

## Packages

### 1. `auth` (Identity)

The core package that defines `auth.Identity`. An `Identity` represents an authenticated user, service account, or system.

**Key Features:**

- Stores core user details (ID, Email, Type, Groups, Scopes, Seats).
- Provides context helpers: `FromContext()`, `Context()`.
- Provides gRPC metadata helpers for passing identities between microservices: `FromIncomingMetadata()`, `OutgoingMetadata()`.
- Provides gRPC server interceptors for promoting incoming metadata into handler context: `UnaryInterceptor`, `StreamInterceptor`.
- JWT parsing: `FromJWT()` decodes tokens into an `Identity`.
- Supports trusted internal callers by marking known service accounts as system identities with `AddSystemEmail()`.
- Supports human super admins with `AddAdminEmail()` while keeping them as user identities.
- Supports credentials scoped below a signed-in session: `Restricted` disables the privileged and open-role bypasses, and `AuthzRoles` carries the issuer's role allowlist for the service to enforce.

**Scoped credentials:**

`AuthzRoles` distinguishes an absent claim from an empty one, and the difference is load-bearing:

| Claim in the token | `AuthzRoles` | Meaning |
| --- | --- | --- |
| absent, or `null` | `nil` | unrestricted |
| `"authz_roles": []` | `[]string{}` (non-nil, length 0) | restricted to no roles at all |
| `"authz_roles": ["roles/x"]` | `["roles/x"]` | restricted to those roles |

Never normalise the empty case to nil: collapsing the two turns the most restricted credential into the least restricted one. The library carries the allowlist; the consuming service intersects the roles it gathers against it.

**Example Usage:**

```go
package main

import (
    "context"

    auth "go.alis.build/iam/v3"
)

func main() {
    auth.AddSystemEmail("alis-build@my-project.iam.gserviceaccount.com")
    auth.AddAdminEmail("admin@example.com")

    identity := &auth.Identity{
        ID:    "alis-build@my-project.iam.gserviceaccount.com",
        Email: "alis-build@my-project.iam.gserviceaccount.com",
        Type:  auth.ServiceAccount,
    }

    ctx := identity.Context(context.Background())
    caller := auth.MustFromContext(ctx)

    if caller.IsSystem() {
        // Trusted internal service account.
    }
}
```

**gRPC Server Example:**

```go
server := grpc.NewServer(
    grpc.UnaryInterceptor(auth.UnaryInterceptor),
    grpc.StreamInterceptor(auth.StreamInterceptor),
)
_ = server
```

### 2. `authn` (Authentication)

Provides a client for authenticating users via OAuth2/OIDC.

**Key Features:**

- Generates authorization URLs (`AuthorizeURL`).
- Exchanges authorization codes for tokens (`ExchangeCode`).
- Refreshes tokens (`Refresh`).
- Validates tokens (`ValidateToken`, `Authenticate`) by syncing and verifying against JWKS public keys.
  RS256 (RSA, 2048 bits or more) and ES256 (P-256) are accepted; the header's `alg` must match the
  type of the key its `kid` names. A `kid` it does not know makes it fetch the JWKS again, at most
  once a minute.
- `KeySet` does the same for code that reads tokens itself: `authn.NewKeySet(jwksURL).Verify(ctx, token)`
  checks the signature only; expiry, audience and the other claims are the caller's.

**Example Usage:**

```go
client := &authn.Client{
    AuthURL:     "...",
    TokenURL:    "...",
    JWKSURL:     "...",
    ID:          "client-id",
    Secret:      "client-secret",
}

// 1. Redirect user to auth provider
url := client.AuthorizeURL("http://localhost:8080/callback","random-state-string")

// 2. Exchange code for tokens
tokens, err := client.ExchangeCode("http://localhost:8080/callback",code)

// 3. Authenticate to ensure tokens are valid
valid, err := client.Authenticate(tokens, time.Now())
```

### 3. `authz` (Authorization)

Provides an `Authorizer` to check if a given `auth.Identity` has the necessary roles to perform an action. It evaluates IAM policies to determine role bindings.

**Key Features:**

- Extract roles from an identity's attached IAM policy or explicit Google Cloud IAM policies.
- Check if an identity has specific roles: `HasRole(roles []string, policies ...*iampb.Policy)`.
- Restricted identities never pass via an open role or the privileged bypass; they pass only for roles they explicitly carry.

**Example Usage:**

```go
identity := auth.MustFromContext(ctx)
authorizer := authz.MustNew(identity)

// Check if the identity has a required role within the provided policies
hasRole := authorizer.HasRole([]string{"roles/viewer", "roles/editor"}, myPolicy)
if !hasRole {
    return status.Error(codes.PermissionDenied, "unauthorized")
}
```

### 4. `policypool` (Concurrent Policy Fetching)

A utility to fetch Google Cloud IAM policies (`*iampb.Policy`) concurrently, making authorization checks against multiple resources significantly faster.

**Key Features:**

- Built on `golang.org/x/sync/errgroup`.
- Fetch from local or remote gRPC methods (`AddFromRemoteMethod`, `AddFromLocalMethod`).
- Wait and collect all policies (`WaitPolicies`).

**Example Usage:**

```go
pool := policypool.New()

// Add concurrent policy fetch requests
pool.AddFromRemoteMethod(ctx, remoteClient.GetIamPolicy, "resources/A")
pool.AddFromRemoteMethod(ctx, remoteClient.GetIamPolicy, "resources/B")

// Block and retrieve all policies
policies, err := pool.WaitPolicies()
if err != nil {
    return err
}

// Pass policies to authorizer
authorizer.HasRole([]string{"roles/admin"}, policies...)
```
