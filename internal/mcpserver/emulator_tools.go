package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/famclaw/famclaw/internal/emulator"
	"github.com/mark3labs/mcp-go/mcp"
)

// EmulatorAPI is the emulator-manager seam the MCP tools depend on.
// *emulator.Manager implements it; tests substitute a fake so no emulator
// is ever spawned during unit tests.
type EmulatorAPI interface {
	List(ctx context.Context) ([]emulator.ProfileState, error)
	Start(ctx context.Context, name string) error
	Stop(ctx context.Context, name string) error
	Health(ctx context.Context, name string) (emulator.Health, error)
}

// emulatorToolDefs returns the tool definitions for the emulator surface.
// All three are registered only when policy.Tools["emulator"] is true
// (default off, same opt-in convention as shell).
func emulatorToolDefs() []mcp.Tool {
	return []mcp.Tool{
		mcp.NewTool("emulator.list",
			mcp.WithDescription("List configured emulator profiles with running state, console port, and restart budget."),
		),
		mcp.NewTool("emulator.start",
			mcp.WithDescription("Start the named emulator profile (idempotent; waits for boot). Requires tools.emulator policy."),
			mcp.WithString("name", mcp.Required(), mcp.Description("Emulator profile name from emulator.list")),
		),
		mcp.NewTool("emulator.stop",
			mcp.WithDescription("Stop the named emulator profile. Requires tools.emulator policy."),
			mcp.WithString("name", mcp.Required(), mcp.Description("Emulator profile name from emulator.list")),
		),
	}
}

// handleEmulatorList implements the emulator.list tool.
func handleEmulatorList(ctx context.Context, emu EmulatorAPI) (*mcp.CallToolResult, error) {
	states, err := emu.List(ctx)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(states)
	if err != nil {
		return nil, fmt.Errorf("encoding emulator list: %w", err)
	}
	return mcp.NewToolResultText(string(data)), nil
}

// handleEmulatorStart implements the emulator.start tool.
func handleEmulatorStart(ctx context.Context, emu EmulatorAPI, args map[string]any) (*mcp.CallToolResult, error) {
	name, _ := args["name"].(string)
	if name == "" {
		return mcp.NewToolResultText("emulator.start requires a non-empty name argument."), nil
	}
	if err := emu.Start(ctx, name); err != nil {
		return nil, err
	}
	h, err := emu.Health(ctx, name)
	if err != nil {
		return mcp.NewToolResultText(fmt.Sprintf("started %q", name)), nil
	}
	data, err := json.Marshal(h)
	if err != nil {
		return mcp.NewToolResultText(fmt.Sprintf("started %q", name)), nil
	}
	return mcp.NewToolResultText(string(data)), nil
}

// handleEmulatorStop implements the emulator.stop tool.
func handleEmulatorStop(ctx context.Context, emu EmulatorAPI, args map[string]any) (*mcp.CallToolResult, error) {
	name, _ := args["name"].(string)
	if name == "" {
		return mcp.NewToolResultText("emulator.stop requires a non-empty name argument."), nil
	}
	if err := emu.Stop(ctx, name); err != nil {
		return nil, err
	}
	return mcp.NewToolResultText(fmt.Sprintf("stopped %q", name)), nil
}

// emulatorSoftError is the reply when the policy enables emulator tools but
// no manager was wired (e.g. stub mode without an emulator config).
func emulatorSoftError(tool string) *mcp.CallToolResult {
	return mcp.NewToolResultText(
		fmt.Sprintf("[android-control] %s: emulator management is not configured on this server.", tool),
	)
}
