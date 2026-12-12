package shellagent

import (
	"context"
	"errors"
)

func rpcResult(socket protocolSocket, ctx context.Context, request message, result any) {
	send(socket, ctx, map[string]any{"type": "rpc-result", "id": request.ID, "service": request.Service, "result": result})
}
func rpcError(socket protocolSocket, ctx context.Context, request message, err error) {
	frame := map[string]any{"type": "rpc-error", "id": request.ID, "service": request.Service, "error": err.Error()}
	var refusal *permissionRequiredError
	if errors.As(err, &refusal) {
		for key, value := range refusal.fields() {
			frame[key] = value
		}
	}
	send(socket, ctx, frame)
}
func (s *Server) handleRPC(socket protocolSocket, ctx context.Context, agents *agentService, request message, body []byte) {
	if request.Service == "hostedServers" {
		// Installs download and start a server; keep the socket's read
		// loop free. Writes are serialized per connection.
		go func() {
			result, err := s.handleHostedServersRPC(ctx, request)
			if err != nil {
				rpcError(socket, ctx, request, err)
				return
			}
			rpcResult(socket, ctx, request, result)
		}()
		return
	}
	var result any
	var err error
	switch request.Service {
	case "agent":
		result, err = agents.handle(ctx, request)
	case "calendar":
		result, err = s.handleCalendarRPC(ctx, request)
	case "fileSearch":
		result, err = s.handleFileSearchRPC(ctx, request)
	case "secrets":
		result, err = s.handleSecretsRPC(ctx, request)
	case "ftp", "sftp":
		result, err = s.handleNetworkFileRPC(ctx, socket, request)
	case "externalOpen":
		result, err = s.handleExternalOpenRPC(ctx, request)
	case "associations":
		result, err = s.handleAssociationsRPC(request)
	case "fileImport":
		result, err = s.handleFileImportRPC(request)
	case "clipboard":
		result, err = s.handleClipboardRPCWithSocket(socket, request, body)
	case "drag":
		result, err = s.handleDragRPC(socket, request, body)
	case "lan":
		result, err = s.handleLANRPC(request)
	case "sessions":
		result, err = s.handleSessionsRPC(request)
	case "system":
		result, err = s.handleSystemRPC(ctx, request)
	case "http":
		result, err = s.handleHTTPRPCBody(ctx, request, body)
	case "apps":
		result, err = s.handleAppsRPC(ctx, request)
	case "permissions":
		result, err = s.handlePermissionsRPC(socket, request)
	case "permissionRequest":
		result, err = s.handlePermissionRequestRPC(ctx, request)
	case "servers":
		result, err = s.handleServersRPC(ctx, request)
	default:
		err = errors.New("unsupported Shell service")
	}
	if err != nil {
		rpcError(socket, ctx, request, err)
		return
	}
	if fields, ok := result.(map[string]any); ok {
		if body, ok := fields[httpReplyBodyKey].(httpReplyBody); ok {
			delete(fields, httpReplyBodyKey)
			fields["bodyFrame"] = true
			sendBinary(socket, ctx, map[string]any{"type": "rpc-result", "id": request.ID, "service": request.Service, "result": fields}, body)
			return
		}
	}
	rpcResult(socket, ctx, request, result)
}
