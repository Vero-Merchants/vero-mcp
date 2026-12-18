package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Vero-Receipts/vero-mcp/pkg/domain"
	"github.com/mark3labs/mcp-go/mcp"
	plaid "github.com/plaid/plaid-go/v29/plaid"
)

// ConnectBankAccountHandler creates a Plaid Link token and returns a URL
// for the user to connect their bank account in a browser. With an item_id the
// session repairs that existing connection.
func (h *ToolHandlers) ConnectBankAccountHandler(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	itemID := stringArg(req, "item_id")

	var resp *plaid.LinkTokenCreateResponse
	var err error
	if itemID == "" {
		resp, err = h.PlaidSvc.CreateLinkToken(ctx, h.UserID)
	} else {
		resp, err = h.PlaidSvc.CreateUpdateLinkToken(ctx, h.UserID, itemID)
	}
	if errors.Is(err, domain.ErrNotFound) {
		return mcp.NewToolResultError("no bank connection with that item_id; use get_accounts to list connections"), nil
	}
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to create link token: %v", err)), nil
	}
	linkToken := resp.GetLinkToken()

	baseURL, err := h.WebServer.EnsureRunning()
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to start local web server: %v", err)), nil
	}

	// Register a pending channel to wait for the user to complete Plaid Link.
	ch := h.WebServer.RegisterLinkWait(linkToken)

	linkURL := fmt.Sprintf("%s/plaid/link?token=%s", baseURL, linkToken)

	// Wait for the user to complete the flow in background (with timeout).
	go func() {
		select {
		case publicToken := <-ch:
			h.WebServer.CleanupLinkWait(linkToken)
			if itemID != "" {
				return // the existing connection was repaired in place
			}
			// Logged to stderr: stdout carries the MCP protocol.
			if _, err := h.PlaidSvc.ExchangePublicToken(context.Background(), h.UserID, publicToken); err != nil {
				slog.Error("link bank account", "error", err)
			}
		case <-time.After(30 * time.Minute):
			h.WebServer.CleanupLinkWait(linkToken)
		}
	}()

	return mcp.NewToolResultText(fmt.Sprintf(
		"Please open the following URL in your browser to connect your bank account:\n\n%s\n\nThe link expires in 30 minutes.",
		linkURL,
	)), nil
}

// GetAccountsHandler returns the user's bank accounts and the status of each
// bank connection.
func (h *ToolHandlers) GetAccountsHandler(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	accounts, connections, err := h.PlaidSvc.AccountsWithStatus(ctx, h.UserID)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to get accounts: %v", err)), nil
	}

	data, _ := json.Marshal(map[string]interface{}{"accounts": accounts, "connections": connections})
	return mcp.NewToolResultText(string(data)), nil
}

// DisconnectAccountHandler removes a bank connection by account ID.
func (h *ToolHandlers) DisconnectAccountHandler(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	accountID := stringArg(req, "account_id")
	if accountID == "" {
		return mcp.NewToolResultError("account_id is required"), nil
	}

	if err := h.PlaidSvc.DeleteAccount(ctx, h.UserID, accountID); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to disconnect account: %v", err)), nil
	}

	return mcp.NewToolResultText(fmt.Sprintf("Account %s disconnected (all accounts under the same institution have been removed)", accountID)), nil
}
