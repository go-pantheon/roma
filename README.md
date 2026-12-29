<div align="center">
  <h1>⚙️ Roma Game Core Business Service</h1>
  <p><em>High-performance game core business service framework for the go-pantheon ecosystem</em></p>
</div>

<p align="center">
<a href="https://github.com/go-pantheon/roma/actions"><img src="https://github.com/go-pantheon/roma/workflows/Go/badge.svg" alt="Build Status"></a>
<a href="https://github.com/go-pantheon/roma/releases"><img src="https://img.shields.io/github/v/release/go-pantheon/roma" alt="Latest Release"></a>
<a href="https://github.com/go-kratos/kratos"><img src="https://img.shields.io/badge/Kratos-v3.0.0-blue" alt="Kratos"></a>
<a href="https://pkg.go.dev/github.com/go-pantheon/roma"><img src="https://pkg.go.dev/badge/github.com/go-pantheon/roma" alt="GoDoc"></a>
<a href="https://goreportcard.com/report/github.com/go-pantheon/roma"><img src="https://goreportcard.com/badge/github.com/go-pantheon/roma" alt="Go Report Card"></a>
<a href="https://github.com/go-pantheon/roma/blob/main/LICENSE"><img src="https://img.shields.io/github/license/go-pantheon/roma" alt="License"></a>
<a href="https://deepwiki.com/go-pantheon/roma"><img src="https://deepwiki.com/badge.svg" alt="Ask DeepWiki"></a>
</p>

<p align="center">
  <a href="README.md">English</a> | <a href="README_zh.md">中文</a>
</p>

## About Roma

Roma contains three Go services for players, rooms and public message publishing. They share one repository and deploy independently.

For more information, please visit: [deepwiki/go-pantheon/roma](https://deepwiki.com/go-pantheon/roma)

## About the go-pantheon Ecosystem

**go-pantheon** is an out-of-the-box game server framework that provides high-performance, high-availability game server cluster solutions based on microservice architecture. Roma serves as the game business logic implementation component, collaborating with other core services to form a complete game service ecosystem:

- **Roma**: Game core business service, responsible for game logic processing and data management
- **Janus**: Gateway service, responsible for client connection handling and request forwarding
- **Lares**: Account service, responsible for user authentication and account management
- **Senate**: Backend management service, providing operational management interfaces

## Core Advantages

### 🏗️ Microservice Architecture
- **Monorepo Management**: Unified code management with independent service deployment
- **Dynamic Scaling**: User-transparent online scaling and load balancing
- **Service Discovery**: Automatic service registration and discovery based on etcd

### ⚡ High-Performance Processing
- **Async Architecture**: Distributed Worker pattern and event-driven design
- **Smart Routing**: Player and room requests use distinct routing keys. Public message reports count Redis replies.
- **Memory Optimization**: Efficient memory management and object pool design

### 🛠️ Development Efficiency
- **Code Generation**: Automated code generation based on Protobuf and Excel
- **Hot Reload**: Configuration table hot updates and grayscale deployment support
- **Testing Tools**: Built-in Mercury client simulation tool

### 📊 Operations & Monitoring
- **Distributed Tracing**: OpenTelemetry distributed tracing
- **Metrics Monitoring**: Prometheus real-time monitoring and alerting
- **Health Checks**: Comprehensive service health checks and failover

## Game Module Support

| Service | Responsibilities | Routing and storage |
| --- | --- | --- |
| [Player](app/player) | Player state, heroes and inventory | Janus routes by session UID. MongoDB stores snapshots. |
| [Room](app/room) | Membership, requests and approvals | Janus uses route_id. Redis stores the directory and MongoDB stores snapshots. |
| [Broadcaster](app/broadcaster) | Public push, multicast and broadcast | Trusted gRPC and HTTP callers publish through Redis. |

## System Architecture

```mermaid
flowchart LR
    Client --> Janus
    Janus -->|UID| Player
    Janus -->|route_id| Room
    Player --> MongoDB
    Room --> MongoDB
    Room --> Redis
    Publisher -->|gRPC / HTTP| Broadcaster
    Broadcaster -->|PUBLISH| Redis
```

[Ownership and recovery](docs/spaces.md) govern player and room writes. Room details are authoritative for membership. Private messages use bound streams.

[Public publishing](docs/architecture.md#公开消息) requires network isolation and upstream authorization. Only gRPC exposes multicast reports. Redis can acknowledge a publish with zero subscribers. These acknowledgements cannot establish player delivery. Janus does not consume the legacy Redis feed. Never automatically resend an uncertain publication. See the [local demo and request parameters](tools/roomdemo/README.md#公开消息).

## Tech Stack

Roma uses the following core technologies:

| Technology/Component | Purpose                      | Version |
| -------------------- | ---------------------------- | ------- |
| Go                   | Primary development language | 1.27.5+   |
| go-kratos            | Microservice framework       | v3.0.0  |
| gRPC                 | Inter-service communication  | v1.73.0 |
| Protobuf             | Data serialization           | v1.36.6 |
| etcd                 | Service discovery & registry | v3.6.1  |
| Redis                | Routing table cache          | v9.11.0 |
| MongoDB              | Data storage                 | v2.2.2  |
| PostgreSQL           | Data storage                 | v16.3   |
| OpenTelemetry        | Distributed tracing          | v1.37.0 |
| Prometheus           | Monitoring system            | v1.22.0 |
| Google Wire          | Dependency injection         | v0.6.0  |
| zap                  | Logging                      | v1.27.0 |
| Buf                  | Protobuf management          | Latest  |
| fabrica-kit          | go-pantheon toolkit          | v0.0.20 |
| fabrica-net          | go-pantheon network lib      | v0.0.21 |
| fabrica-util         | go-pantheon utility lib      | v0.0.28 |

## Quick Start

### Quick Experience

If you want to quickly experience Roma game services, please follow these steps:

#### 1. Install Basic Services

Ensure the following services are installed and running properly:
- **etcd**: Service discovery and configuration management
- **MongoDB**: Primary data storage
- **PostgreSQL**: Relational data storage
- **Redis**: Routing table storage

#### 2. Configure Services

```bash
# Copy configuration template
cd app/player
cp -r configs.tmpl/ configs/

# Edit configuration files, modify the following:
# - Database connection information
# - Service port settings
# - etcd and Redis connection addresses
```

Configuration file example modification:
```yaml
# configs/config.yaml
server:
  http:
    addr: 0.0.0.0:8000
  grpc:
    addr: 0.0.0.0:9000

data:
  database:
    source: "mongodb://localhost:27017/roma"
  redis:
    addr: "localhost:6379"

registry:
  etcd:
    endpoints: ["localhost:2379"]
```

#### 3. Start Janus Gateway Service

First, start the Janus gateway service as the traffic entry point:

```bash
# Please refer to go-pantheon/janus project documentation to start the gateway service
# Ensure Janus service starts on default ports and can discover Roma services
```

#### 4. Start Player Service

```bash
# In the app/player directory
make run
```

#### 5. Configure and Start Mercury Testing Tool

```bash
# Copy Mercury configuration template
cd mercury
cp -r configs.tmpl/ configs/

# Edit configuration file, check TCP connection address
# Ensure the TCP address in config points to Janus gateway service
```

Configuration file key points:
```yaml
# mercury/configs/config.yaml
client:
  tcp:
    addr: "localhost:17001"  # Janus gateway TCP port
```

```bash
# Start Mercury from project root
make mercury
```

Mercury will connect to Player service through Janus gateway and execute basic functionality tests.

## Project Structure

Roma adopts monorepo architecture to manage multiple independently deployable microservices:

```
.
├── api/                # Shared API protocol definitions
│   ├── client/         # Client communication protocols
│   ├── db/             # Database model definitions
│   └── server/         # Server internal protocols
├── app/                # Independent game service cluster
│   ├── broadcaster/    # Public message publisher
│   ├── player/         # Player service (independent deployment)
│   └── room/           # Room service (independent deployment)
├── exceldata/          # Shared game configuration data
├── gamedata/           # Shared game data processing logic
├── gen/                # Auto-generated code
├── mercury/            # Independent testing tool service
├── pkg/                # Shared libraries and core components
│   ├── universe/       # Core business framework
│   └── util/           # Utility functions
└── vulcan/             # Independent code generation tool service
```

### Development Environment Setup

If you want to participate in Roma development, please follow these steps to set up a complete development environment:

#### 1. Initialize Development Environment

```bash
# Install repository hooks
python3 -B tools/quality.py install

# To download and install code generators separately, run make install-generators
```

#### 2. Add New API Protocols (Example: Adding new module under Player service)

**Add Client Protocols**

**Important Notes**:
- Module names and file names must be consistent
- Client messages use `CS` (Client to Server) and `SC` (Server to Client) prefixes
- Server push messages use `@push` annotation

1. Create new service definition in `api/client/message/` directory:

```protobuf
// api/client/message/item_service.proto (filename consistent with module name)
syntax = "proto3";

package api.client.message;

service NewModuleService {
	// Dev command list
	rpc Echo (CSEcho) returns (SCEcho) {
		option (google.api.http) = {
			post: "/newmodule/echo"
			body: "*"
		};
	};
}

// Client request message (CS prefix)
message CSEcho {
  string msg = 1;
}

// Server response message (SC prefix)
// Define response codes: 0: default failure, 1: success, others: custom error codes
message SCEcho {
  Code code = 1; // Response code
	enum Code {
		ErrUnspecified = 0; // Please try again later
		Succeeded = 1; // Succeeded
	}

  string msg = 2;
}

// Server push message
message SCPushEcho {
  string msg = 1;
}
```

2. Update module and sequence definitions:

```protobuf
// api/client/module/modules.proto
enum ModuleID {
  NewModule = 8; // Module name consistent with filename
}

// api/client/sequence/newmodule.proto (filename consistent with module name)
enum NewModuleSeq {
  Echo = 1;
  // @push (use @push annotation)
  PushEcho = 2;
}
```

**Generate API Protocol Code**

After writing protocols, run the following command to generate code:

```bash
# Generate API protocol code
make api
```

**Add Database Models if Needed**

Define data models in `api/db/player/` directory:

```protobuf
// api/db/player/newmodule.proto
syntax = "proto3";

package player.v1;

option go_package = "api/db/player/v1;dbv1";

// Basic Information
message NewModuleProto {
  string name = 1; // @gotags: bson:"name"
  int32 type = 2; // @gotags: bson:"type"
  int64 created_at = 3; // @gotags: bson:"created_at"
}

// Add new module to UserModuleProto
message UserModuleProto {
  oneof module {
    // ...
    NewModuleProto new_module = 3;
  }
}
```

**Generate DB Protocol Code**

After writing protocols, run the following command to generate code:

```bash
# Generate database model code
make db
```

#### 3. Implement Business Logic (Reference app/player/internal/app/hero/gate architecture)

**Create Module Directory Structure**

```bash
mkdir -p app/player/internal/app/newmodule/gate/{service,biz,domain,registry}
mkdir -p app/player/internal/app/newmodule/gate/domain/object
```

**Create Service Layer**

```go
// app/player/internal/app/newmodule/gate/service/newmodule.go
package service

import (
    "context"

    "log/slog"
    "github.com/go-pantheon/roma/app/player/internal/app/newmodule/gate/biz"
    "github.com/go-pantheon/roma/app/player/internal/core"
    climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

type NewModuleService struct {
    climsg.UnimplementedNewModuleServiceServer

    uc  *biz.NewModuleUseCase
    log *slog.Logger
}

func NewNewModuleService(logger *slog.Logger, uc *biz.NewModuleUseCase) climsg.NewModuleServiceServer {
    return &NewModuleService{
        log: logger.With("module", "player/newmodule/gate/service"),
        uc:  uc,
    }
}

func (s *NewModuleService) Echo(ctx context.Context, cs *climsg.CSEcho) (*climsg.SCEcho, error) {
    // Convert to core.Context for accessing user data and game state
    return s.uc.Echo(ctx.(core.Context), cs)
}
```

**Create Biz Layer (Business Logic Layer)**

```go
// app/player/internal/app/newmodule/gate/biz/newmodule.go
package biz

import (
    "log/slog"
    "github.com/go-pantheon/roma/app/player/internal/app/newmodule/gate/domain"
    "github.com/go-pantheon/roma/app/player/internal/core"
    climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

func NewNewModuleUseCase(mgr *core.Manager, logger *slog.Logger,
    newmoduleDo *domain.NewModuleDomain,
) *NewModuleUseCase {
    uc := &NewModuleUseCase{
        log:         logger.With("module", "player/newmodule/gate/biz"),
        mgr:         mgr,
        newmoduleDo: newmoduleDo,
    }

    // Register event listeners
    // mgr.RegisterOnCreatedEvent(uc.onCreated)

    return uc
}

type NewModuleUseCase struct {
    log         *slog.Logger
    mgr         *core.Manager
    newmoduleDo *domain.NewModuleDomain
}

func (uc *NewModuleUseCase) Echo(ctx core.Context, cs *climsg.CSEcho) (*climsg.SCEcho, error) {
    sc := &climsg.SCEcho{}

    // Input validation
    if len(cs.Msg) == 0 {
        sc.Code = climsg.SCEcho_ErrUnspecified
        return sc, nil
    }

    // Call domain service to handle business logic
    result, err := uc.newmoduleDo.ProcessEcho(ctx, cs.Msg)
    if err != nil {
        uc.log.ErrorContext(ctx, "process echo failed", "error", err)
        sc.Code = climsg.SCEcho_ErrUnspecified
        return sc, nil
    }

    // Mark user data as changed (for auto-save)
    // ctx.Changed(object.ModuleKey)

    sc.Code = climsg.SCEcho_Succeeded
    sc.Msg = result

    return sc, nil
}
```

**Create Domain Layer (Domain Service Layer)**

```go
// app/player/internal/app/newmodule/gate/domain/newmodule.go
package domain

import (
    "log/slog"
    "github.com/go-pantheon/roma/app/player/internal/core"
    // "github.com/go-pantheon/roma/app/player/internal/app/newmodule/gate/domain/object"
)

type NewModuleDomain struct {
    log *slog.Logger
}

func NewNewModuleDomain(logger *slog.Logger) *NewModuleDomain {
    return &NewModuleDomain{
        log: logger.With("module", "player/newmodule/gate/domain"),
    }
}

func (do *NewModuleDomain) ProcessEcho(ctx core.Context, msg string) (string, error) {
    // Access user data
    // user := ctx.User()

    // Implement specific business rules
    // e.g.: verify permissions, check conditions, update state, etc.
    processedMsg := "Echo: " + msg

    do.log.InfoContext(ctx, "processed echo message", "input", msg, "output", processedMsg)

    return processedMsg, nil
}
```

**Create Domain Object (Domain Objects)**

```go
// app/player/internal/app/newmodule/gate/domain/object/newmodule.go
package object

import (
    climsg "github.com/go-pantheon/roma/gen/api/client/message"
    dbv1 "github.com/go-pantheon/roma/gen/api/db/player/v1"
)

const ModuleKey = "newmodule"

// NewModuleData domain object, defines data structure for new module
type NewModuleData struct {
    Name      string
    Type      int32
    Count     int64
    CreatedAt int64
}

// Decode from database model
func (o *NewModuleData) DecodeServer(p *dbv1.NewModuleProto) *NewModuleData {
    if p == nil {
        return o
    }

    o.Name = p.Name
    o.Type = p.Type
    o.CreatedAt = p.CreatedAt

    return o
}

// Encode to database model
func (o *NewModuleData) EncodeServer() *dbv1.NewModuleProto {
    return &dbv1.NewModuleProto{
        Name:      o.Name,
        Type:      o.Type,
        CreatedAt: o.CreatedAt,
    }
}

// Encode to client protocol (if needed)
func (o *NewModuleData) EncodeClient() *climsg.NewModuleProto {
    return &climsg.NewModuleProto{
        Name: o.Name,
        Type: o.Type,
    }
}
```

**Create Registry Layer (Service Registration)**

```go
// app/player/internal/app/newmodule/gate/registry/registry.go
package registry

import (
    "log/slog"
    "github.com/go-kratos/kratos/v3/transport/grpc"
    "github.com/go-kratos/kratos/v3/transport/http"
    climsg "github.com/go-pantheon/roma/gen/api/client/message"
)

func NewNewModuleRegistrar(svc climsg.NewModuleServiceServer) *NewModuleRegistrar {
    return &NewModuleRegistrar{
        svc: svc,
    }
}

type NewModuleRegistrar struct {
    svc climsg.NewModuleServiceServer
}

func (r *NewModuleRegistrar) GrpcRegister(s *grpc.Server) {
    climsg.RegisterNewModuleServiceServer(s, r.svc)
    slog.Info("Register newmodule gRPC service")
}

func (r *NewModuleRegistrar) HttpRegister(s *http.Server) {
    climsg.RegisterNewModuleServiceHTTPServer(s, r.svc)
    slog.Info("Register newmodule HTTP service")
}
```

#### 4. Configure Dependency Injection (Provider)

**Provider Files for Each Layer**

```go
// app/player/internal/app/newmodule/gate/service/provider.go
package service

import "github.com/google/wire"

var ProviderSet = wire.NewSet(
    NewNewModuleService,
)

// app/player/internal/app/newmodule/gate/biz/provider.go
package biz

import "github.com/google/wire"

var ProviderSet = wire.NewSet(
    NewNewModuleUseCase,
)

// app/player/internal/app/newmodule/gate/domain/provider.go
package domain

import "github.com/google/wire"

var ProviderSet = wire.NewSet(
    NewNewModuleDomain,
)

// app/player/internal/app/newmodule/gate/registry/provider.go
package registry

import "github.com/google/wire"

var ProviderSet = wire.NewSet(
    NewNewModuleRegistrar,
)

// app/player/internal/app/newmodule/gate/provider.go
package gate

import (
    "github.com/go-pantheon/roma/app/player/internal/app/newmodule/gate/biz"
    "github.com/go-pantheon/roma/app/player/internal/app/newmodule/gate/domain"
    "github.com/go-pantheon/roma/app/player/internal/app/newmodule/gate/registry"
    "github.com/go-pantheon/roma/app/player/internal/app/newmodule/gate/service"
    "github.com/google/wire"
)

var ProviderSet = wire.NewSet(
    biz.ProviderSet,
    domain.ProviderSet,
    service.ProviderSet,
    registry.ProviderSet,
)

// app/player/internal/app/newmodule/provider.go
package newmodule

import (
    "github.com/go-pantheon/roma/app/player/internal/app/newmodule/gate"
    "github.com/google/wire"
)

var ProviderSet = wire.NewSet(
    gate.ProviderSet,
)
```

**Register to Application Layer**

```go
// app/player/internal/app/provider.go
// Add NewModule's ProviderSet to existing provider.go file
var ProviderSet = wire.NewSet(
    // ... existing providers
    newmodule.ProviderSet,  // Add this line
)

// app/player/internal/server/http.go
// Register HTTP service
func NewHTTPServer(c *conf.Server,
    // ... other parameters
    newmoduleRegistrar *newmoduleregistry.NewModuleRegistrar,
) *http.Server {
    // ... server configuration

    // Register NewModule service
    newmoduleRegistrar.HttpRegister(srv)

    return srv
}

// app/player/internal/server/grpc.go
// Register gRPC service
func NewGRPCServer(c *conf.Server,
    // ... other parameters
    newmoduleRegistrar *newmoduleregistry.NewModuleRegistrar,
) *grpc.Server {
    // ... server configuration

    // Register NewModule service
    newmoduleRegistrar.GrpcRegister(srv)

    return srv
}
```

#### 5. Generate Code

```bash
# Generate dependency injection code
make wire
```

#### 6. Build and Run

```bash
# Build service
make build

# Start service
make run app=player
```

#### 7. Test HTTP Interfaces with RESTful Tools

Roma services automatically generate HTTP interfaces. You can use Postman, curl, or other RESTful testing tools for module testing:

```bash
# Test item creation interface
curl -X POST http://localhost:19001/newmodule/echo \
  -H "Content-Type: application/json" \
  -d '{
    "msg": "Hello, World!"
  }'

# Test new module interface
curl -X GET http://localhost:19001/newmodule/echo \
  -H "Content-Type: application/json" \
  -d '{
    "msg": "Hello, World!"
  }'
```

You can also use graphical tools like Postman:
1. Import generated OpenAPI documentation (usually accessible at `/swagger` endpoint)
2. Configure request headers and parameters
3. Send requests and verify response results

**Testing Key Points**:
- Check if HTTP status codes are correct
- Verify response data format and content
- Test various boundary conditions and error scenarios
- Confirm data is correctly stored in database

## Ecosystem Integration

Roma seamlessly integrates with the go-pantheon ecosystem:

- **Janus Gateway**: Automatic service discovery and routing forwarding, protocols automatically distributed to corresponding modules
- **Senate Management**: Supports backend management interfaces, providing operational data and management functions

## Contributing

Welcome to contribute code! Please follow the standard GitHub workflow: Fork → Branch → Commit → Pull Request

**Development Guidelines**: Follow Go best practices, add tests, update documentation, ensure CI passes

## License

This project is licensed under the [MIT License](https://github.com/go-pantheon/roma/blob/main/LICENSE).

---

<div align="center">
  <p>✨ <strong>Roma Game Core Business Service</strong> - High-performance game server framework<p>
  <p>🏛️ <em>Part of the go-pantheon ecosystem</em> 🏛️</p>
</div>

## Development checks

Run `python3 -B tools/check.py quick` from the repository root. See [check prerequisites and commands](docs/conventions.md) and [repository layout](docs/architecture.md).

Run `python3 -B tools/quality.py licenses` with `go-licenses` v2.0.1 to check dependencies. Use `make license-report` for [local reports](.hack/LICENSE-CHECK.md).
