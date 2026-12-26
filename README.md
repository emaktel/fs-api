# FreeSWITCH Call Control API

A RESTful API service written in Go for controlling FreeSWITCH calls via Event Socket Library (ESL).

## Overview

This service provides a simple, stateless HTTP API for controlling FreeSWITCH call operations. It listens on localhost port 37274 and communicates with FreeSWITCH via the Event Socket Library.

## Features

- **36 API Endpoints**: 12 Call Control + 3 Query + 2 Registrations + 19 Callcenter Management
  - Call Control: Hangup, Transfer, Bridge, Answer, Hold/Unhold, Record, DTMF, Park, Originate, Conference (add people, list them, remove one)
  - Query: List Calls, Call Details, FreeSWITCH Status
  - Registrations: List and count active SIP registrations, filtered by realm/domain
  - Callcenter: Queue CRUD, Agent CRUD, Tier CRUD, Member listing, counts
- **Bearer Token Authentication**: Secure remote access with configurable API tokens
  - Localhost requests bypass authentication for convenience
  - Multiple token support for different clients/users
  - Optional and backward compatible
- **Context-Based Authorization**: Optional multi-tenant security via `X-Allowed-Contexts` header
  - Restrict operations by FreeSWITCH context (e.g., domain/tenant)
  - Wildcard `*` support for super admin access
  - Backward compatible (no header = unrestricted access)
- **RESTful Design**: Clean JSON API with full [OpenAPI 3.0 specification](openapi.yaml)
- **Production Ready**: UUID validation, request tracing, structured logging, graceful shutdown
- **Systemd Integration**: Runs as a system service with automatic restart
- **Health Monitoring**: Built-in health check endpoint with ESL connection testing

## Installation

### Quick Install (Recommended)

Use the automated installation script:

```bash
# Clone the repository
git clone https://github.com/emaktel/fs-api.git
cd fs-api

# Run the installer (auto-detects OS and architecture)
./install.sh
```

The installer will:
- Download the correct binary for your platform
- Install to `/usr/local/bin/fs-api`
- Set up systemd service (Linux only)
- Enable auto-start on boot

### Manual Installation

Download the binary for your platform from [releases](https://github.com/emaktel/fs-api/releases/latest):

```bash
# Linux AMD64
wget https://github.com/emaktel/fs-api/releases/download/v0.3.0/fs-api-linux-amd64
chmod +x fs-api-linux-amd64
sudo mv fs-api-linux-amd64 /usr/local/bin/fs-api

# Install systemd service (Linux)
sudo cp fs-api.service /etc/systemd/system/fs-api.service
sudo systemctl daemon-reload
sudo systemctl enable fs-api
sudo systemctl start fs-api
```

### Installation Locations

After installation:
- **Binary Location**: `/usr/local/bin/fs-api`
- **Service File**: `/etc/systemd/system/fs-api.service` (Linux)
- **Working Directory**: `/usr/local/bin`

## Configuration

The API can be configured using environment variables. If environment variables are not set, the following defaults are used:

### Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `FSAPI_PORT` | API server port | `37274` |
| `ESL_HOST` | FreeSWITCH ESL host address | `localhost` |
| `ESL_PORT` | FreeSWITCH ESL port | `8021` |
| `ESL_PASSWORD` | FreeSWITCH ESL password | `ClueCon` |
| `FSAPI_AUTH_TOKENS` | Comma-separated Bearer tokens for authentication | *(none)* |
| `BROADCAST_URL` | WebSocket worker base URL for real-time event broadcasts | *(none)* |
| `BROADCAST_SECRET` | Auth token for the broadcast endpoint (`X-Worker-Auth` header) | *(none)* |
| `POSTGREST_RO_DB_URL` | PostgREST read-only API base (e.g. `https://host/api`). Used to build `RESOLVE_URL` when that is not set | *(none)* |
| `POSTGREST_KEY` | PostgREST bearer token. Used as `RESOLVE_SECRET` when that is not set | *(none)* |
| `RESOLVE_URL` | REST endpoint to resolve extension+domain → user UUID. Overrides the one built from `POSTGREST_RO_DB_URL` (`<base>/rpc/resolve_extension_user`) | derived from `POSTGREST_RO_DB_URL`, else *(none)* |
| `RESOLVE_SECRET` | Bearer token for the resolve endpoint. Overrides `POSTGREST_KEY` | `POSTGREST_KEY`, else *(none)* |
| `LIVE_CALL_EMITTER` | `on` runs the live call state emitter (see [Live call state emitter](#live-call-state-emitter)); `off` or unset leaves it off. Set it in the service's environment (an `EnvironmentFile`); any other value is logged as an error and the emitter stays off | `off` |
| `POSTGREST_RW_DB_URL` | PostgREST read-write API base. The emitter posts its batches to `<base>/rpc/live_call_ingest` with `POSTGREST_KEY` | *(none)* |

### Bearer Token Authentication

The API supports Bearer token authentication to secure remote access:

- **Localhost Bypass**: Requests from localhost (127.0.0.1, ::1) always bypass authentication
- **Remote Requests**: Require valid Bearer token when `FSAPI_AUTH_TOKENS` is configured
- **Multiple Tokens**: Supports comma-separated tokens for different clients/users
- **Backward Compatible**: If no tokens configured, behaves like version 0.2.0 (no auth required)

**Configuration**:
```bash
# Single token
export FSAPI_AUTH_TOKENS="your-secret-token-here"

# Multiple tokens (comma-separated)
export FSAPI_AUTH_TOKENS="token1,token2,token3"
```

**Usage**:
```bash
# Localhost - no auth required
curl http://localhost:37274/v1/status

# Remote - requires Bearer token
curl -H "Authorization: Bearer your-secret-token-here" http://example.com:37274/v1/status
```

### Configuration Examples

**Using Environment Variables (Recommended for Production)**:
```bash
# Set environment variables
export FSAPI_PORT="8080"
export ESL_HOST="freeswitch.example.com"
export ESL_PORT="8021"
export ESL_PASSWORD="MySecurePassword"
export FSAPI_AUTH_TOKENS="your-secret-token-here"

# Run the service
fs-api
```

**Using Systemd with Environment Variables**:

Edit `/etc/systemd/system/fs-api.service` and add environment variables:
```ini
[Service]
Environment="FSAPI_PORT=8080"
Environment="ESL_HOST=freeswitch.example.com"
Environment="ESL_PORT=8021"
Environment="ESL_PASSWORD=MySecurePassword"
Environment="FSAPI_AUTH_TOKENS=your-secret-token-here"
ExecStart=/usr/local/bin/fs-api
```

Then reload and restart:
```bash
systemctl daemon-reload
systemctl restart fs-api.service
```

### Default Settings (No Environment Variables)

If no environment variables are set, the API uses these defaults:

- **API Host**: All interfaces (0.0.0.0)
- **API Port**: 37274 (FSAPI)
- **Base Path**: `/v1`
- **ESL Host**: localhost
- **ESL Port**: 8021
- **ESL Password**: ClueCon

## Service Management

### Check Service Status
```bash
systemctl status fs-api.service
```

### Start/Stop/Restart Service
```bash
systemctl start fs-api.service
systemctl stop fs-api.service
systemctl restart fs-api.service
```

### Enable/Disable Auto-start on Boot
```bash
systemctl enable fs-api.service
systemctl disable fs-api.service
```

### View Logs
```bash
# Follow logs in real-time
journalctl -u fs-api.service -f

# View recent logs
journalctl -u fs-api.service -n 100

# View logs since boot
journalctl -u fs-api.service -b
```

## Authorization

### Context-Based Authorization

All call control and query endpoints support optional context-based authorization via the `X-Allowed-Contexts` header. This enables multi-tenant security by restricting API operations to specific FreeSWITCH contexts (domains/tenants).

#### Header Format

```
X-Allowed-Contexts: context1,context2,context3
```

Or for super admin access:
```
X-Allowed-Contexts: *
```

#### Authorization Modes

| Header Value | Behavior | Use Case |
|-------------|----------|----------|
| *(empty/missing)* | Unrestricted access | Internal API calls, backward compatibility |
| `*` | Unrestricted access (explicit) | Super admin, monitoring tools |
| `context1.com` | Single context only | Regular user assigned to one tenant |
| `context1.com,context2.com` | Multiple contexts | User managing multiple tenants |

#### How It Works

When a request includes the `X-Allowed-Contexts` header:

1. **Call operations** (hangup, transfer, hold, etc.): The API resolves the call's context using `uuid_dump` (checking `variable_accountcode`, `Caller-Context`, and `variable_domain_name` in order) and verifies it matches one of the allowed contexts
2. **Call listing**: The API cross-references `show calls` with `show channels` to resolve call context when `accountcode` is not set
3. **Originate operations**: The API validates the requested `context` parameter against allowed contexts
4. **Bridge operations**: Both call UUIDs are validated against allowed contexts

#### Examples

**Unrestricted access (no header)**:
```bash
curl http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef
```

**Super admin with wildcard**:
```bash
curl -H "X-Allowed-Contexts: *" \
  http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef
```

**Single context restriction**:
```bash
curl -H "X-Allowed-Contexts: customer1.example.com" \
  -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/hangup
```

**Multiple contexts**:
```bash
curl -H "X-Allowed-Contexts: customer1.example.com,customer2.example.com" \
  http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef
```

**Originate with context validation**:
```bash
curl -H "X-Allowed-Contexts: customer1.example.com" \
  -X POST http://localhost:37274/v1/calls/originate \
  -H "Content-Type: application/json" \
  -d '{
    "aleg": "user/1000@customer1.example.com",
    "bleg": "&park()",
    "context": "customer1.example.com"
  }'
```

#### Error Responses

**Call not found**:
```json
{
  "status": "error",
  "message": "Call a1b2c3d4-e5f6-7890-1234-567890abcdef not found"
}
```

**Unauthorized context (403 Forbidden)**:
```json
{
  "status": "error",
  "message": "Call a1b2c3d4-e5f6-7890-1234-567890abcdef belongs to context 'customer2.example.com' which is not in your allowed contexts: [customer1.example.com]"
}
```

**Originate with unauthorized context**:
```json
{
  "status": "error",
  "message": "Cannot originate call in context 'customer2.example.com' - not in your allowed contexts: [customer1.example.com]"
}
```

#### Protected Endpoints

The following endpoints enforce context authorization when `X-Allowed-Contexts` header is present:

- ✅ `GET /v1/calls/{uuid}` - Get call details
- ✅ `POST /v1/calls/{uuid}/hangup` - Hangup call
- ✅ `POST /v1/calls/{uuid}/transfer` - Transfer call
- ✅ `POST /v1/calls/{uuid}/answer` - Answer call
- ✅ `POST /v1/calls/{uuid}/hold` - Hold/unhold call
- ✅ `POST /v1/calls/{uuid}/record` - Start/stop recording
- ✅ `POST /v1/calls/{uuid}/dtmf` - Send DTMF
- ✅ `POST /v1/calls/{uuid}/park` - Park call
- ✅ `POST /v1/calls/{uuid}/conference` - Add a participant ("add people") in an fs-api `sp-<uuid>` room on the `softphone` profile; the bridged partner must be the same tenant; the caller's `toll_allow` gates external dial-out like a normal call
- ✅ `GET /v1/calls/{uuid}/conference` - List the participants of the call's fs-api room
- ✅ `DELETE /v1/calls/{uuid}/conference/{participant}` - Remove a participant; it must be in the call's own room, or ringing for it
- ✅ `POST /v1/calls/bridge` - Bridge two calls (validates both UUIDs)
- ✅ `POST /v1/calls/originate` - Originate call (validates context parameter)
- ✅ All `/v1/callcenter/queues/*` endpoints - Validated by queue `name@domain`
- ✅ All `/v1/callcenter/agents/*` endpoints - The agent must belong to an allowed context: its contact's `domain_name=`, its `user/<ext>@<domain>` contact, or its `<name>@<domain>` name (a `domain` body field is ignored)
- ✅ All `/v1/callcenter/tiers/*` endpoints - Validated by queue `name@domain`
- ✅ `GET /v1/callcenter/queues` - List filtered by queue domain
- ✅ `GET /v1/callcenter/agents` - List filtered by the same agent-ownership rule
- ✅ `GET /v1/callcenter/tiers` - List filtered by queue domain
- ✅ `GET /v1/registrations` - List filtered by `realm` field
- ✅ `GET /v1/registrations/count` - Count filtered by `realm` field

**Unprotected Endpoints** (system-level, no context validation):
- `GET /v1/status` - FreeSWITCH status
- `GET /health` - Health check

---

## API Endpoints

### Health Check
```bash
GET /health
```

**Example**:
```bash
curl http://localhost:37274/health
```

**Response**:
```json
{
  "status": "healthy",
  "version": "0.4.2"
}
```

---

### 1. List All Calls
Retrieve a list of all active calls, filtered by allowed contexts.

```bash
GET /v1/calls
```

**Required Header**:
```
X-Allowed-Contexts: context1,context2,* (required)
```

**Description**: This endpoint returns all active calls filtered by the `X-Allowed-Contexts` header. The header is **mandatory** for this endpoint:
- `X-Allowed-Contexts: *` - Returns all active calls (super admin/unrestricted access)
- `X-Allowed-Contexts: context1.com` - Returns calls belonging to a single context
- `X-Allowed-Contexts: context1.com,context2.com` - Returns calls belonging to any of the specified contexts

**Examples**:

**Get all calls (unrestricted)**:
```bash
curl -H "X-Allowed-Contexts: *" http://localhost:37274/v1/calls
```

**Get calls for specific context**:
```bash
curl -H "X-Allowed-Contexts: customer1.example.com" http://localhost:37274/v1/calls
```

**Get calls for multiple contexts**:
```bash
curl -H "X-Allowed-Contexts: customer1.example.com,customer2.example.com" http://localhost:37274/v1/calls
```

**Find a call by its SIP Call-ID**:
```bash
curl -G -H "X-Allowed-Contexts: customer1.example.com" \
  --data-urlencode "sip_call_id=7f3k2m9qv1c8@198.51.100.7" http://localhost:37274/v1/calls
```
A SIP client knows the Call-ID of its call but not the channel's UUID. The answer is the one call that has a leg with that Call-ID, or no row. The row says which leg it is: `sip_call_id` for the A-leg, `b_sip_call_id` for the B-leg.

**Response (Success)**:
```json
{
  "status": "success",
  "row_count": 2,
  "rows": [
    {
      "uuid": "a1b2c3d4-e5f6-7890-1234-567890abcdef",
      "direction": "inbound",
      "created": "2025-11-07 17:47:10",
      "created_epoch": "1762555630",
      "name": "sofia/internal/100@domain.com",
      "state": "CS_EXECUTE",
      "cid_name": "100",
      "cid_num": "100",
      "dest": "5146272886",
      "callstate": "ACTIVE",
      "accountcode": "customer1.example.com",
      "b_uuid": "e5f6-7890-1234-5678-90abcdef1234",
      "b_direction": "outbound",
      "b_created": "2025-11-07 17:47:10",
      "b_name": "sofia/external/+15551234567",
      "b_state": "CS_EXCHANGE_MEDIA",
      "b_cid_name": "Caller",
      "b_cid_num": "+15551234567",
      "b_callstate": "ACTIVE"
    },
    {
      "uuid": "b2c3d4e5-f6-7890-1234-567890abcdef2",
      "direction": "inbound",
      "created": "2025-11-07 17:48:15",
      "created_epoch": "1762555695",
      "name": "sofia/internal/101@domain.com",
      "state": "CS_EXECUTE",
      "cid_name": "101",
      "cid_num": "101",
      "dest": "5146272887",
      "callstate": "ACTIVE",
      "accountcode": "customer1.example.com",
      "b_uuid": ""
    }
  ]
}
```

**Error Response (Missing Header)**:
```json
{
  "status": "error",
  "message": "X-Allowed-Contexts header is required for this endpoint"
}
```

**Error Response (Unauthorized Context)**:
```json
{
  "status": "error",
  "message": "Call a1b2c3d4-e5f6-7890-1234-567890abcdef belongs to context 'other.example.com' which is not in your allowed contexts: [customer1.example.com]"
}
```

**Notes**:
- `row_count` shows the number of calls returned
- `rows` contains the list of all active calls matching the allowed contexts
- Each row contains call summary information from FreeSWITCH's `show calls` output
- Empty `rows` list means no active calls match the specified contexts
- This endpoint requires the `X-Allowed-Contexts` header (unlike other endpoints where it's optional)

---

### 2. Get Call Details
Retrieve complete call information including both A-leg and B-leg details.

```bash
GET /v1/calls/{uuid}
```

**Description**: This endpoint efficiently retrieves full call details using a 3-step process:
1. Looks up the call using `show calls as json` to get both A-leg and B-leg UUIDs
2. Dumps A-leg channel variables using `uuid_dump <uuid> json`
3. Dumps B-leg channel variables using `uuid_dump <uuid> json` (if B-leg exists)

All data is returned as properly structured JSON objects. You can query by either A-leg or B-leg UUID.

**Example**:
```bash
curl http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef
```

**Response (Bridged Call - Two Legs)**:
```json
{
  "status": "success",
  "call_info": {
    "uuid": "a1b2c3d4-e5f6-7890-1234-567890abcdef",
    "direction": "inbound",
    "created": "2025-11-07 17:47:10",
    "created_epoch": "1762555630",
    "name": "sofia/internal/100@domain.com",
    "state": "CS_EXECUTE",
    "cid_name": "100",
    "cid_num": "100",
    "dest": "5146272886",
    "callstate": "ACTIVE",
    "accountcode": "domain.com",
    "b_uuid": "e5f6-7890-1234-5678-90abcdef1234",
    "b_direction": "outbound",
    "b_created": "2025-11-07 17:47:10",
    "b_name": "sofia/external/+15551234567",
    "b_state": "CS_EXCHANGE_MEDIA",
    "b_cid_name": "Caller",
    "b_cid_num": "+15551234567",
    "b_callstate": "ACTIVE"
  },
  "aleg": {
    "uuid": "a1b2c3d4-e5f6-7890-1234-567890abcdef",
    "details": {
      "Channel-Name": "sofia/internal/100@domain.com",
      "Channel-State": "CS_EXECUTE",
      "Call-Direction": "inbound",
      "Caller-Caller-ID-Name": "100",
      "Caller-Caller-ID-Number": "100",
      "Answer-State": "answered",
      "Caller-Destination-Number": "5146272886"
    }
  },
  "bleg": {
    "uuid": "e5f6-7890-1234-5678-90abcdef1234",
    "details": {
      "Channel-Name": "sofia/external/+15551234567",
      "Channel-State": "CS_EXCHANGE_MEDIA",
      "Call-Direction": "outbound",
      "Caller-Caller-ID-Name": "Caller",
      "Caller-Caller-ID-Number": "+15551234567",
      "Answer-State": "answered"
    }
  }
}
```

**Response (Single Leg Call)**:
```json
{
  "status": "success",
  "call_info": {
    "uuid": "a1b2c3d4-e5f6-7890-1234-567890abcdef",
    "direction": "inbound",
    "created": "2025-11-07 18:06:21",
    "name": "sofia/internal/100@domain.com",
    "state": "CS_EXECUTE",
    "cid_name": "100",
    "cid_num": "100",
    "dest": "*9667",
    "callstate": "ACTIVE",
    "b_uuid": "",
    "b_direction": "",
    "b_name": ""
  },
  "aleg": {
    "uuid": "a1b2c3d4-e5f6-7890-1234-567890abcdef",
    "details": {
      "Channel-Name": "sofia/internal/100@domain.com",
      "Channel-State": "CS_EXECUTE",
      "Call-Direction": "inbound",
      "Caller-Caller-ID-Name": "100",
      "Caller-Caller-ID-Number": "100",
      "Answer-State": "answered"
    }
  }
}
```

**Notes**:
- `call_info` contains summary information from FreeSWITCH's `show calls` output
- `aleg` contains full channel details for the A-leg from `uuid_dump`
- `bleg` is only included if the call has a B-leg (bridged call)
- All b_ prefixed fields in `call_info` will be empty strings for single-leg calls
- You can query using either the A-leg UUID or B-leg UUID

**Error Response (Call Not Found)**:
```json
{
  "status": "error",
  "message": "Call a1b2c3d4-e5f6-7890-1234-567890abcdef not found"
}
```

---

### 3. Hangup Call
Terminate a specific call leg.

```bash
POST /v1/calls/{uuid}/hangup
```

**Request Body** (optional):
```json
{
  "cause": "USER_BUSY"
}
```

**Example**:
```bash
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/hangup \
  -H "Content-Type: application/json" \
  -d '{"cause":"NORMAL_CLEARING"}'
```

**Response**:
```json
{
  "status": "success",
  "message": "Call a1b2c3d4-e5f6-7890-1234-567890abcdef hung up with cause NORMAL_CLEARING"
}
```

---

### 4. Transfer Call
Transfer a call to a new destination in the dialplan. Supports transferring A-leg (default), B-leg, or both legs.

```bash
POST /v1/calls/{uuid}/transfer
```

**Request Body**:
```json
{
  "destination": "5000",
  "leg": "aleg",
  "dialplan": "XML",
  "context": "internal"
}
```

**Parameters**:
- `destination` (required): Destination extension or number
- `leg` (optional): Who to transfer - `"aleg"` (default), the call's own party; `"bleg"`, the other one; or `"both"`.
  When people were added to the call (*Add to Conference*), `"bleg"` is the one participant left with it, and the call
  itself ends, as the A-leg of a bridge does; `409` while there are several. `"other"` means the same as `"bleg"`: a
  release that knows nothing of this refuses it, where `"bleg"` would transfer the call itself.
- `dialplan` (optional): Dialplan type - defaults to `"XML"` when context is provided
- `context` (optional): Dialplan context - if provided, dialplan will also be sent (defaults to "XML")

**Note**: `dialplan` and `context` are sent as a pair. If you omit `context`, the `dialplan` parameter is ignored.

**Example 1 - Basic transfer (A-leg, no context)**:
```bash
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/transfer \
  -H "Content-Type: application/json" \
  -d '{"destination":"5000"}'
```

**Example 2 - Transfer with context (dialplan defaults to XML)**:
```bash
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/transfer \
  -H "Content-Type: application/json" \
  -d '{"destination":"5000","context":"internal"}'
```

**Example 3 - Transfer B-leg**:
```bash
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/transfer \
  -H "Content-Type: application/json" \
  -d '{"destination":"*9664","context":"pbx.example.com","leg":"bleg"}'
```

**Example 4 - Transfer both legs**:
```bash
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/transfer \
  -H "Content-Type: application/json" \
  -d '{"destination":"5000","context":"internal","leg":"both"}'
```

**Response**:
```json
{
  "status": "success",
  "message": "Call a1b2c3d4-e5f6-7890-1234-567890abcdef (A-leg) transferred to 5000 dialplan XML context internal"
}
```

---

### 5. Bridge Calls
Bridge two separate call legs together.

```bash
POST /v1/calls/bridge
```

**Request Body** (required):
```json
{
  "uuid_a": "a1b2c3d4-e5f6-7890-1234-567890abcdef",
  "uuid_b": "e5f6-7890-1234-5678-90abcdef1234"
}
```

**Example**:
```bash
curl -X POST http://localhost:37274/v1/calls/bridge \
  -H "Content-Type: application/json" \
  -d '{"uuid_a":"a1b2c3d4-e5f6-7890-1234-567890abcdef","uuid_b":"e5f6-7890-1234-5678-90abcdef1234"}'
```

**Response**:
```json
{
  "status": "success",
  "message": "Calls a1b2c3d4-e5f6-7890-1234-567890abcdef and e5f6-7890-1234-5678-90abcdef1234 bridged"
}
```

---

### 6. Answer Call
Answer a ringing call.

```bash
POST /v1/calls/{uuid}/answer
```

**Example**:
```bash
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/answer
```

**Response**:
```json
{
  "status": "success",
  "message": "Call a1b2c3d4-e5f6-7890-1234-567890abcdef answered"
}
```

---

### 7. Hold/Unhold Call
Place a call on hold or unhold it.

```bash
POST /v1/calls/{uuid}/hold
```

**Request Body** (required):
```json
{
  "action": "hold"
}
```

Valid actions: `hold` or `unhold`

**Example**:
```bash
# Put call on hold
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/hold \
  -H "Content-Type: application/json" \
  -d '{"action":"hold"}'

# Take call off hold
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/hold \
  -H "Content-Type: application/json" \
  -d '{"action":"unhold"}'
```

**Response**:
```json
{
  "status": "success",
  "message": "Call a1b2c3d4-e5f6-7890-1234-567890abcdef hold"
}
```

---

### 8. Record Call
Start or stop recording a call.

```bash
POST /v1/calls/{uuid}/record
```

**Request Body for Start**:
```json
{
  "action": "start",
  "filename": "/var/lib/freeswitch/recordings/customer1.example.com/call_12345.wav"
}
```

The file must be a `.wav` or `.mp3` under `/var/lib/freeswitch/recordings/<the call's domain>/`; anything else is refused with 400.

**Request Body for Stop**:
```json
{
  "action": "stop"
}
```

**Example**:
```bash
# Start recording
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/record \
  -H "Content-Type: application/json" \
  -d '{"action":"start","filename":"/var/lib/freeswitch/recordings/customer1.example.com/call_12345.wav"}'

# Stop recording
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/record \
  -H "Content-Type: application/json" \
  -d '{"action":"stop"}'
```

**Response**:
```json
{
  "status": "success",
  "message": "Recording start for call a1b2c3d4-e5f6-7890-1234-567890abcdef"
}
```

---

### 9. Send DTMF
Send DTMF digits to a call leg.

```bash
POST /v1/calls/{uuid}/dtmf
```

**Request Body**:
```json
{
  "digits": "1234#",
  "duration": 150
}
```

- `digits` (required): DTMF sequence to send
- `duration` (optional): Tone duration in milliseconds (default: 100)

**Example**:
```bash
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/dtmf \
  -H "Content-Type: application/json" \
  -d '{"digits":"1234#","duration":150}'
```

**Response**:
```json
{
  "status": "success",
  "message": "DTMF 1234# sent to call a1b2c3d4-e5f6-7890-1234-567890abcdef"
}
```

---

### 10. Park Call
Park a specific call leg.

```bash
POST /v1/calls/{uuid}/park
```

**Example**:
```bash
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/park
```

**Response**:
```json
{
  "status": "success",
  "message": "Call a1b2c3d4-e5f6-7890-1234-567890abcdef parked"
}
```

---

### 11. Add to Conference
Merge a call (and its bridged partner) into a server-mixed conference room and dial an additional
participant into it ("add people"). On the first call this moves both legs of the bridge into a
per-call room, `sp-<uuid>`, on the `softphone` conference profile; subsequent calls reuse that
room. (Bridging is 2-party; 3+ parties need a mixer — `mod_conference` — so this is the standard
way to escalate a 1:1 to n-way.)

```bash
POST /v1/calls/{uuid}/conference
```

**Request Body**:
```json
{
  "destination": "200",
  "tollAllow": "domestic,international"
}
```

**Parameters**:
- `destination` (required): Extension or external number to add (sanitized to digits, `+`, `*`, `#`)
- `tollAllow` (optional): The originating extension's toll/dial classes, forwarded as a channel
  variable so the dialplan gates external dial-out exactly like a normal outbound call. Empty
  (or omitted) for internal-extension adds.

**Example**:
```bash
curl -X POST http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/conference \
  -H "Content-Type: application/json" \
  -H "X-Allowed-Contexts: customer1.example.com" \
  -d '{"destination":"200"}'
```

**Response**:
```json
{
  "status": "success",
  "message": "Queued 200 into conference sp-a1b2c3d4-e5f6-7890-1234-567890abcdef",
  "participant_uuid": "0c6f1f0e-6f1c-4f0b-9d53-0f6f4f3f2b1a"
}
```

`participant_uuid` is the participant's leg from its first ring until it leaves. They join once they
answer; until then nobody in the room hears them ring. The participant sees the extension that adds
them calling (its number, and its `effective_caller_id_name`), and an outside number sees what the
extension's own calls present (its `outbound_caller_id_name` and `_number`).

**Who is there**:
```bash
curl "http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/conference?participant=0c6f1f0e-6f1c-4f0b-9d53-0f6f4f3f2b1a" \
  -H "X-Allowed-Contexts: customer1.example.com"
```
```json
{
  "status": "success",
  "conference": "sp-a1b2c3d4-e5f6-7890-1234-567890abcdef",
  "participants": [
    { "uuid": "a1b2c3d4-e5f6-7890-1234-567890abcdef", "state": "joined", "number": "101", "name": "Ana Roy" },
    { "uuid": "b7d1c2e3-1111-4222-8333-444455556666", "state": "joined", "number": "+15145550142" },
    { "uuid": "0c6f1f0e-6f1c-4f0b-9d53-0f6f4f3f2b1a", "state": "ringing" }
  ]
}
```
Anyone on the call can ask, a participant too. Every leg that has joined is listed, with who is on it: an extension, or an
outside number. The call that asks is listed by its own uuid. An extension that is forwarded to an outside phone is listed as
the extension. A leg that hasn't joined is only known by its uuid, so ask about it with `participant` (repeatable, 20 at
most): `ringing`, or `ended` once it declined, didn't answer or left.
A call that isn't in a conference fs-api started, or no longer, answers `409`.

**Removing someone**, whether they have joined or still ring:
```bash
curl -X DELETE http://localhost:37274/v1/calls/a1b2c3d4-e5f6-7890-1234-567890abcdef/conference/0c6f1f0e-6f1c-4f0b-9d53-0f6f4f3f2b1a \
  -H "X-Allowed-Contexts: customer1.example.com"
```

**While it lasts**, a conference is as good as a plain call for whoever is on it. fs-api sees to it as people join, leave,
hold and resume:
- Each extension's phone shows who the other is (`uuid_display`); of several, whoever has been there longest and how many more
  there are (`Ana Roy +2`). That changes each time someone joins or leaves, which a client can take as its cue to ask who is
  there.
- Once two people are left, one hears the hold music of the other, and either can transfer the other, with `leg` `bleg`.
- Someone who holds a call of three doesn't have the others hear their hold music.
- Whoever completes an attended transfer from their phone puts its target in their place in the conference
  (`inline_destination`).
- Whoever is left alone is hung up after a second, unless someone who was added still rings. Once everyone has left, whoever
  still rings stops ringing.

**Notes**:
- Needs a conference profile named **`softphone`** in `conference.conf` (FusionPBX: Conference
  Profiles). Leave out its sounds, so that nobody hears the merge:
  ```xml
  <profile name="softphone">
    <param name="rate" value="8000"/>
    <param name="interval" value="20"/>
    <param name="energy-level" value="15"/>
    <param name="moh-sound" value="silence"/>
    <param name="comfort-noise" value="false"/>
  </profile>
  ```
  The endpoint verifies the join (it lists the room until both legs are in it) and returns `503` when it
  doesn't complete, as it doesn't without the profile. A `suppress-events` of the profile must leave
  `add-member` and `del-member` alone: they are how fs-api hears who comes and goes.
- Each leg is moved with its own `uuid_transfer <uuid> conference:<room>@softphone inline`, after
  `park_after_bridge=true` is set on both: the partner is held as the bridge ends, and moved once it is
  parked. (`uuid_transfer -both` moves one leg only when the bridge variable is stale.) Of a call on hold,
  whoever is held is parked first: FreeSWITCH hangs them up when the one that holds leaves the bridge.
- The conference flag `mintwo` would end the room before the target of an attended transfer has joined it, so
  fs-api hangs up whoever stays alone itself. It looks at every room when it connects to FreeSWITCH, and every
  5 minutes, for an end it didn't hear of.
- Participants are dialed in the background, so `200` means **queued**: ask who is there to learn whether
  they answered. It is an `originate` of its own, not the conference's `bgdial`: FreeSWITCH (1.10.12) crashes
  when a conference ends while its `bgdial` still rings someone.
- The participant is dialed through the call's own dialplan, where the variable `conference_added_to`
  names the room. Whatever answers there joins, voicemail too: it would greet the room and record it.
  To count an extension that doesn't answer as unanswered, hang up in the dialplan extension that leads
  to voicemail, after the condition that selects its calls:
  ```xml
  <condition field="${user_exists}" expression="^true$"/>
  <condition field="${conference_added_to}" expression="^.+$" break="on-true">
    <action application="hangup" data="NO_ANSWER"/>
  </condition>
  <!-- then the condition whose actions lead to voicemail, as before -->
  ```

---

### 12. Originate Call
Initiate a new call between two endpoints.

```bash
POST /v1/calls/originate
```

**Request Body** (required):
```json
{
  "aleg": "user/1001@customer1.example.com",
  "bleg": "9005551212",
  "dialplan": "XML",
  "context": "customer1.example.com",
  "caller_id_name": "John Doe",
  "caller_id_number": "5551234567",
  "timeout_sec": 60
}
```

Every field must match its shape or the request is refused with 400 (`originate_input.go`); a domain outside X-Allowed-Contexts is 403:
- `aleg` (required): one `user/<extension>@<domain>`.
- `bleg`: `&park()` (the default), or a dialplan extension, number or feature code, which needs `context`.
- `dialplan`: `XML`. `context`: a domain name.
- `caller_id_name`: letters, digits, spaces and `. , ' _ ( ) # + -`. `caller_id_number`: digits with an optional leading `+`.
- `timeout_sec`: ring timeout, at most 85 (default 60).
- `channel_variables`: only `origination_uuid` (a canonical uuid). `callback_url` is not accepted.

**Example**:
```bash
curl -X POST http://localhost:37274/v1/calls/originate \
  -H "Content-Type: application/json" \
  -H "X-Allowed-Contexts: customer1.example.com" \
  -d '{
    "aleg": "user/1001@customer1.example.com",
    "bleg": "9005551212",
    "context": "customer1.example.com",
    "caller_id_name": "Test Call",
    "caller_id_number": "5551234567"
  }'
```

**Response**:
```json
{
  "status": "success",
  "data": {
    "response": "a1b2c3d4-e5f6-7890-1234-567890abcdef"
  }
}
```

**Description**: Initiates a new call using FreeSWITCH's originate command. The response contains the UUID of the originated call or job UUID if using bgapi.

---

### 13. Get FreeSWITCH Status
Retrieve detailed status information from the FreeSWITCH server.

```bash
GET /v1/status
```

**Example**:
```bash
curl http://localhost:37274/v1/status
```

**Response**:
```json
{
  "status": "success",
  "data": {
    "systemStatus": "ready",
    "uptime": {
      "years": 0,
      "days": 1,
      "hours": 2,
      "minutes": 30,
      "seconds": 45,
      "milliseconds": 123,
      "microseconds": 456
    },
    "version": "1.10.8-dev git 4187483 2022-09-06 17:54:16Z 64bit",
    "sessions": {
      "count": {
        "total": 203,
        "active": 5,
        "peak": 22,
        "peak5Min": 14,
        "limit": 5000
      },
      "rate": {
        "current": 0,
        "max": 250,
        "peak": 12,
        "peak5Min": 12
      }
    },
    "idleCPU": {
      "used": 0,
      "allowed": 98.67
    },
    "stackSizeKB": {
      "current": 240,
      "max": 8192
    }
  }
}
```

**Description**: Returns detailed, structured JSON status information from FreeSWITCH, including:
- System status (ready/not ready)
- Server uptime breakdown
- FreeSWITCH version information
- Session statistics (current, peak, limits)
- Call rate information
- CPU usage metrics
- Stack size information

---

## Registrations API Endpoints

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/v1/registrations` | List active SIP registrations (filtered by realm) |
| `GET` | `/v1/registrations/count` | Count active SIP registrations |

Both endpoints require the `X-Allowed-Contexts` header. Results are filtered by the `realm` field of each registration entry, which contains the SIP domain (e.g. `customer1.example.com`).

**List registrations for a specific tenant:**
```bash
curl http://localhost:37274/v1/registrations \
  -H "Authorization: Bearer <token>" \
  -H "X-Allowed-Contexts: customer1.example.com"
```

**Count registrations across multiple tenants:**
```bash
curl http://localhost:37274/v1/registrations/count \
  -H "Authorization: Bearer <token>" \
  -H "X-Allowed-Contexts: customer1.example.com,customer2.example.com"
```

Each registration row contains: `reg_user`, `realm`, `token`, `url`, `expires`, `network_ip`, `network_port`, `network_proto`, `hostname`, `metadata`.

---

## Callcenter API Endpoints

> Full details for all callcenter endpoints are in the [OpenAPI spec](openapi.yaml).

### Queue Endpoints

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/v1/callcenter/queues` | List all queues (filtered by domain) |
| `GET` | `/v1/callcenter/queues/count` | Count queues |
| `GET` | `/v1/callcenter/queues/{queue_name}/agents` | List agents in a queue |
| `GET` | `/v1/callcenter/queues/{queue_name}/agents/count` | Count agents (supports `?status=` filter) |
| `GET` | `/v1/callcenter/queues/{queue_name}/members` | List members (callers) in a queue |
| `GET` | `/v1/callcenter/queues/{queue_name}/members/count` | Count members in a queue |
| `GET` | `/v1/callcenter/queues/{queue_name}/tiers` | List tiers in a queue |
| `GET` | `/v1/callcenter/queues/{queue_name}/tiers/count` | Count tiers in a queue |
| `POST` | `/v1/callcenter/queues/{queue_name}/load` | Load queue into memory |
| `POST` | `/v1/callcenter/queues/{queue_name}/unload` | Unload queue from memory |
| `POST` | `/v1/callcenter/queues/{queue_name}/reload` | Reload queue configuration |

Queue names use `name@domain` format (e.g. `support@customer1.example.com`).

### Agent Endpoints

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/v1/callcenter/agents` | List all agents (filtered by contact domain) |
| `POST` | `/v1/callcenter/agents` | Add a new agent |
| `PUT` | `/v1/callcenter/agents/{agent_name}` | Set an agent attribute |
| `DELETE` | `/v1/callcenter/agents/{agent_name}` | Delete an agent |

Agents are named by their FusionPBX uuid (or `<name>@<domain>`). An agent belongs to the tenant in its contact (`domain_name=<value>`, or `user/<ext>@<domain>`) or its `<name>@<domain>` name; any `domain` body field is ignored. A uuid-named agent added by a restricted caller (exactly one allowed context, 400 otherwise) belongs to that tenant until its contact is set: only that tenant may change or delete it, and its contact must be in that tenant. fs-api remembers this per box, in memory, for 10 minutes, so set the contact right after the add; an agent added by an unrestricted caller, by FusionPBX, or before an fs-api restart can only get its first contact from an unrestricted caller.

**Add agent, then give it a contact**:
```bash
curl -X POST http://localhost:37274/v1/callcenter/agents \
  -H "Content-Type: application/json" \
  -H "X-Allowed-Contexts: customer1.example.com" \
  -d '{"name":"a1b2c3d4-e5f6-7890-1234-567890abcdef","type":"callback"}'

curl -X PUT http://localhost:37274/v1/callcenter/agents/a1b2c3d4-e5f6-7890-1234-567890abcdef \
  -H "Content-Type: application/json" \
  -H "X-Allowed-Contexts: customer1.example.com" \
  -d '{"key":"contact","value":"user/1001@customer1.example.com"}'
```

**Set agent status**:
```bash
curl -X PUT http://localhost:37274/v1/callcenter/agents/a1b2c3d4-e5f6-7890-1234-567890abcdef \
  -H "Content-Type: application/json" \
  -H "X-Allowed-Contexts: customer1.example.com" \
  -d '{"key":"status","value":"Available"}'
```

Valid agent set keys and values: see `AgentSetRequest` in `openapi.yaml` (`status`, `state`, `contact` = `user/<ext>@<domain>`, `type`, the delay/timer numbers incl. `no_answer_delay_time`, `ready_time`).

### Tier Endpoints

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/v1/callcenter/tiers` | List all tiers (filtered by queue domain) |
| `POST` | `/v1/callcenter/tiers` | Add a new tier |
| `PUT` | `/v1/callcenter/tiers` | Set a tier attribute |
| `DELETE` | `/v1/callcenter/tiers` | Delete a tier |

Tier operations use request bodies (not URL params) since both `queue` and `agent` are required.

**Add tier**:
```bash
curl -X POST http://localhost:37274/v1/callcenter/tiers \
  -H "Content-Type: application/json" \
  -H "X-Allowed-Contexts: customer1.example.com" \
  -d '{"queue":"support@customer1.example.com","agent":"a1b2c3d4-e5f6-7890-1234-567890abcdef","level":"1","position":"1"}'
```

**Delete tier**:
```bash
curl -X DELETE http://localhost:37274/v1/callcenter/tiers \
  -H "Content-Type: application/json" \
  -H "X-Allowed-Contexts: customer1.example.com" \
  -d '{"queue":"support@customer1.example.com","agent":"a1b2c3d4-e5f6-7890-1234-567890abcdef"}'
```

Valid tier set keys: `state`, `level`, `position`.

---

## Error Responses

All endpoints return error responses in the following format:

```json
{
  "status": "error",
  "message": "Details about the error that occurred"
}
```

**Example Error Scenarios**:
- Invalid request body: `400 Bad Request`
- Missing required fields: `400 Bad Request`
- ESL command failure: `500 Internal Server Error`

## Real-Time Call Events

fs-api subscribes to FreeSWITCH ESL events and can broadcast real-time call notifications to a WebSocket worker for delivery to connected clients.

### Event Types

**Extension Ring Detection** — Detects b-legs ringing specific extensions (CHANNEL_CREATE, direction=outbound, domain context): the extension is the one dialed as `user/<extension>`, whatever name its phone registered under, and a loopback leg is skipped, since the phone behind it rings on its own. When `RESOLVE_URL` is configured, resolves the extension to its users (and each user's tenant) via the REST endpoint, then broadcasts a targeted `incoming_call` event to those users, one broadcast per tenant, each carrying that tenant's `domainUuid`. Its `calledNumber` is the number the caller dialed, before any ring group or menu, where the dialplan keeps it (FusionPBX's `caller_destination`).

The resolve endpoint is called with `{ "p_extension": "101", "p_domain_name": "example.com" }` and should return `[{ "user_uuid": "...", "domain_uuid": "..." }]`. Results are cached for 5 minutes.

**Call Lifecycle Tracking** — Once the extension is resolved, fs-api registers the b-leg call UUID (before the ring broadcast is sent) and forwards CHANNEL_ANSWER and CHANNEL_HANGUP events as `call_state` messages to the same users, again one broadcast per tenant. This enables clients to update or dismiss call notifications in real time (e.g. dismiss on answer, show "Ended" on cancel).

### Originated Call Events

For calls initiated via `/v1/calls/originate`, fs-api tracks the call UUID and forwards all ESL events (CHANNEL_CREATE, CHANNEL_ANSWER, CHANNEL_BRIDGE, CHANNEL_HANGUP, CHANNEL_DESTROY) as `call_event` messages to the originating user.

## Live call state emitter

With `LIVE_CALL_EMITTER=on`, fs-api reports every call's legs to the database, which keeps a live call table from them (through its `live_call_ingest` RPC). It runs beside the broadcasts above, which are unchanged.

- **Filter.** The event connection also subscribes to progress, unbridge, `CHANNEL_EXECUTE` and `CHANNEL_HANGUP_COMPLETE`. Each event becomes at most one leg change, only when one of the leg's facts changes (answered, progress, bridged to, held, the application among bridge, ivr, callcenter, conference, voicemail, socket, rxfax (a fax received), transfer and FusionPBX's voicemail, ring group and survey Lua apps, ended). A phone's transfer (REFER) is marked `transferor` on the change where the leg the REFER came in on gets `transfer_disposition=recv_replace`, exactly one leg per transfer, blind or attended. FreeSWITCH raises no transfer event of its own, since sofia's need `fire-transfer-events`, which no profile sets, and a dialplan transfer writes no disposition. A change carries the leg's whole state and its identifying fields. ESL `filter` lines on the event connection keep the `CHANNEL_EXECUTE` of every other application inside FreeSWITCH (most of the stream: every `set` and `export` a dialplan runs), and of conferences all but who joins and leaves; a Lua application that changes no fact is dropped before it is parsed. An event the broadcasts don't take is read with a scan of the headers the emitter uses, not the full parse.
- **Order.** The read loop appends each change before handing the event to any goroutine, so the queue holds the stream's order.
- **Account gate.** An inbound root's changes, and its other legs', wait until its first routing step (a bridge, or one of the applications above other than transfer) or its answer, whichever comes first: an answered call is being handled (a fax received, a feature code) and its record will list it. A call that ends before either is sent at its hang-up when FusionPBX named its account in `domain_name` (the DID's route sets it while the call routes, a phone's directory entry from the start), so every call that reaches an account is in live state however short; one whose route named no account (a number no destination matches) is never sent, nor is an INVITE refused at its digest challenge, which FreeSWITCH reports by its hang-up alone. A call originated through the API is not gated.
- **Queue and sender.** In memory, at most 3,000 changes. One batch in flight, 200 ms after its oldest change or at 200 changes. A 2xx acknowledges it. A `400` with SQLSTATE `22023` (the ingest refusing a malformed batch, our bug) is dropped and logged with `ALERT`. Anything else is retried with backoff from 200 ms to 5 s, with an `ALERT` line after a minute of failures. Changes older than 60 s are discarded, and so is the oldest change when the queue is full; a snapshot then repairs the state. An empty batch every 30 s is the heartbeat.
- **Snapshots** run on every event-connection connect and after a discard. The box fires a `CUSTOM emak::live_call_watermark` event; its `Event-Sequence` is the watermark and its place in the stream is the snapshot's place in the queue. It then lists the channels on its own ESL connection (`show channels as json`, `uuid_dump` per channel) and sends them in parts, the last marked final.
- **Shutdown.** On SIGTERM fs-api stops reading and sends what is queued for up to 5 s before it exits.

**Turn it off on a box** without a deploy: set `LIVE_CALL_EMITTER=off` in the service's environment and `systemctl restart fs-api`. The subscription then goes back to the events the broadcasts and conferences need.

**Logs.** Every line starts with `[LiveCall]`. Once a minute there is one report line: events read and kept by name, `lag`, from FreeSWITCH's `Event-Date-Timestamp` to the read loop finishing with the event, and `loop`, the read loop's own part from reading the frame (p50, p99, max; FreeSWITCH's stamp clock runs up to about 20 ms behind the system's and its event socket delivers in ticks of about 20 ms, so `lag` has a floor of its own and `loop` is what fs-api spends), queue depth, batches (ok, refused, retried, latency), fs-api's CPU (percent of one core) and resident memory, and counters (`seq_not_increasing`, `leg_seq_not_increasing`, `gate_*`: `gate_ended_unrouted` a call sent at its hang-up, `gate_no_account` one that reached no account, `discarded_*`, `snapshots`). The lines hold counts and timings only, never a number, a name or a caller ID. Watch them with `journalctl -u fs-api | grep LiveCall`.

**Budget.** On a call server the emitter must stay under 5 % of one core and 100 MB, cause no `Event queue is full` or listener-killed line in FreeSWITCH's log, and keep the read loop from waiting (`loop` p99 under 10 ms).

## Architecture

### Technology Stack
- **Language**: Go (the version `go.mod` names)
- **Router**: Gorilla Mux
- **Protocol**: HTTP/REST
- **FreeSWITCH Communication**: Event Socket Library (ESL)

### Project Structure
```
├── main.go           # Server initialization, routing, and configuration
├── handlers.go       # Call control endpoint handlers
├── events.go         # ESL event subscriber, ring detection, lifecycle tracking
├── livecall*.go      # Live call state emitter: filter and gate, queue, sender, snapshots, stats
├── cc_handlers.go    # Callcenter endpoint handlers (queues, agents, tiers)
├── cc_parser.go      # Pipe-delimited output parser for mod_callcenter
├── cc_types.go       # Callcenter request/response types
├── auth.go           # Context authorization logic
├── middleware.go     # HTTP middleware functions
├── types.go          # Call control request/response structures
├── esl.go            # The handlers' FreeSWITCH commands (call control, show commands), on a serialized connection
├── esl_client.go     # Raw ESL framing; serialized uuid_dump client; one connection per originate
├── utils.go          # Validation and logging helpers
├── openapi.yaml      # OpenAPI 3.0 specification
├── go.mod            # Go module definition
├── go.sum            # Go dependencies checksums
├── DEVELOPMENT.md    # Development guide
└── README.md         # This file
```

### ESL Integration

fs-api speaks to FreeSWITCH's event socket itself (`esl_client.go`): each connection runs one command at a time, so a reply is always its own command's, and is dialed again once FreeSWITCH has dropped it. `github.com/percipia/eslgo` provides the event type.

## Building from Source

If you need to rebuild the application:

```bash
# Clone the repository
git clone https://github.com/emaktel/fs-api.git
cd fs-api

# Build the binary (compiles all .go files)
go build -o fs-api

# Install it
sudo mv fs-api /usr/local/bin/fs-api

# Restart the service (if using systemd)
sudo systemctl restart fs-api.service
```

## Troubleshooting

### Service Won't Start
```bash
# Check for errors in the logs
journalctl -u fs-api.service -n 50

# Check if port is already in use
ss -tlnp | grep 37274

# Verify binary exists and is executable
ls -l /root/fs-api/fs-api
```

### API Not Responding
```bash
# Verify service is running
systemctl status fs-api.service

# Test with health endpoint
curl http://localhost:37274/health

# Check if listening on correct port
ss -tlnp | grep 37274
```

### FreeSWITCH Connection Issues
- Verify FreeSWITCH is running
- Check ESL is enabled in FreeSWITCH configuration
- Verify ESL password matches (default: ClueCon)
- Check firewall rules if FreeSWITCH is on a different host

## Security Considerations

- **Bearer Token Authentication** (v0.3.0+): Configure `FSAPI_AUTH_TOKENS` to require authentication for remote requests. Generate strong, random tokens (recommended: 32+ characters). Localhost requests bypass authentication for convenience.
- **Context-Based Authorization**: Use the `X-Allowed-Contexts` header to restrict API operations by FreeSWITCH context/tenant
- **Network Binding**: The service binds to all interfaces (0.0.0.0) by default - use a reverse proxy or firewall for external access control
- **HTTPS/TLS**: Use a reverse proxy (nginx, Caddy) to add HTTPS encryption for production deployments
- **Rate Limiting**: Implement rate limiting at the reverse proxy level to prevent abuse
- **ESL Password**: Change the default FreeSWITCH ESL password from "ClueCon" in production
- **Token Management**: Rotate authentication tokens periodically and revoke compromised tokens immediately

## License

This implementation follows the FreeSWITCH Call Control API specification v1.0.0.

## Support

For issues or questions:
- Check service logs: `journalctl -u fs-api.service -f`
- Verify FreeSWITCH ESL connectivity
- Review this README for common troubleshooting steps
