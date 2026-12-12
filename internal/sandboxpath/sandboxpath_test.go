// Package sandboxpath — tests for the shared sandbox-path resolution used by
// the agent file_* tools and the gateway bots that write inbound file
// attachments. The layout contract under test: DMs map to
// conversations/<gateway>/<externalID>, groups to conversations/<gateway>/
// <groupID>, and crafted identities cannot escape the base root.
package sandboxpath

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/gateway"
)

// TestSanitizeDirName tests SanitizeDirName with the strict allowlist
// approach. (Moved verbatim from internal/agent when the logic became the
// shared sandboxpath implementation.)
func TestSanitizeDirName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "valid identity", input: "alice", wantErr: false},
		{name: "valid identity with underscore", input: "user_1", wantErr: false},
		{name: "valid identity with dot", input: "a.b-c", wantErr: false},
		{name: "valid identity with dash", input: "user-name", wantErr: false},
		{name: "empty identity", input: "", wantErr: true},
		{name: "identity with slash", input: "user/name", wantErr: true},
		{name: "identity with backslash", input: "user\\name", wantErr: true},
		{name: "identity with control char", input: "user\x00name", wantErr: true},
		{name: "identity with null char", input: "user\x00name", wantErr: true},
		{name: "identity with special char", input: "user@name", wantErr: true},
		{name: "identity with space", input: "user name", wantErr: true},
		{name: "identity with colon", input: "user:name", wantErr: true},
		{name: "identity with pipe", input: "user|name", wantErr: true},
		{name: "identity with question mark", input: "user?name", wantErr: true},
		{name: "identity with asterisk", input: "user*name", wantErr: true},
		{name: "identity with greater than", input: "user>name", wantErr: true},
		{name: "identity with less than", input: "user<name", wantErr: true},
		{name: "identity with tilde", input: "user~name", wantErr: true},
		{name: "identity with percent", input: "user%name", wantErr: true},
		{name: "identity with ampersand", input: "user&name", wantErr: true},
		{name: "identity with exclamation", input: "user!name", wantErr: true},
		{name: "identity with dollar", input: "user$name", wantErr: true},
		{name: "identity with hash", input: "user#name", wantErr: true},
		{name: "identity with caret", input: "user^name", wantErr: true},
		{name: "identity with paren", input: "user(name", wantErr: true},
		{name: "identity with bracket", input: "user[name", wantErr: true},
		{name: "identity with square bracket", input: "user[name", wantErr: true},
		{name: "identity with brace", input: "user{name", wantErr: true},
		{name: "identity with comma", input: "user,name", wantErr: true},
		{name: "identity with semicolon", input: "user;name", wantErr: true},
		{name: "identity with equals", input: "user=name", wantErr: true},
		{name: "identity with plus", input: "user+name", wantErr: true},
		{name: "identity with slash in middle", input: "user/nam/e", wantErr: true},
		{name: "identity with backslash in middle", input: "user\\nam\\e", wantErr: true},
		{name: "reserved identity dot", input: ".", wantErr: true},
		{name: "reserved identity dotdot", input: "..", wantErr: true},
		{name: "long identity", input: strings.Repeat("a", 256), wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := SanitizeDirName(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for input %q, got nil", tc.input)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error for input %q: %v", tc.input, err)
				}
			}
		})
	}
}

// TestEffectiveRoot_ScopeSelection covers the scope switch: "global" returns
// the base, "" and "conversation" return the per-conversation partition, and
// anything else is rejected.
func TestEffectiveRoot_ScopeSelection(t *testing.T) {
	base := filepath.Join(t.TempDir(), "sandbox")
	dm := gateway.MsgContext{Gateway: "discord", ExternalID: "42", IsGroup: false}

	tests := []struct {
		name   string
		base   string
		scope  string
		msgCtx gateway.MsgContext
		want   string // relative to "" — compared as filepath.Join(base, want) when want != ""
		wantOk bool
	}{
		{name: "global scope returns base", base: base, scope: "global", msgCtx: dm, want: "", wantOk: true},
		{name: "empty scope defaults to conversation partition", base: base, scope: "", msgCtx: dm, want: filepath.Join("conversations", "discord", "42"), wantOk: true},
		{name: "conversation scope returns partition", base: base, scope: "conversation", msgCtx: dm, want: filepath.Join("conversations", "discord", "42"), wantOk: true},
		{name: "invalid scope rejected", base: base, scope: "per-user", msgCtx: dm, wantOk: false},
		{name: "empty base rejected", base: "", scope: "conversation", msgCtx: dm, wantOk: false},
		{name: "global scope ignores hostile identity", base: base, scope: "global", msgCtx: gateway.MsgContext{Gateway: "../etc", ExternalID: "a/b"}, want: "", wantOk: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := EffectiveRoot(tt.base, tt.scope, tt.msgCtx)
			if !tt.wantOk {
				if err == nil {
					t.Fatalf("expected error, got root %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			wantRoot := tt.want
			if wantRoot == "" {
				wantRoot = tt.base
			} else {
				wantRoot = filepath.Join(tt.base, wantRoot)
			}
			if got != wantRoot {
				t.Fatalf("EffectiveRoot = %q, want %q", got, wantRoot)
			}
		})
	}
}

// TestConversationRoot_Table verifies partition keying and containment:
// DMs and groups key different conversations to different roots, and hostile
// identities are rejected before any path is constructed.
func TestConversationRoot_Table(t *testing.T) {
	base := filepath.Join(t.TempDir(), "sandbox")

	tests := []struct {
		name    string
		msgCtx  gateway.MsgContext
		wantRel string // partition relative to base; "" = expect error
	}{
		{
			name:    "DM keyed by external ID",
			msgCtx:  gateway.MsgContext{Gateway: "telegram", ExternalID: "alice", IsGroup: false},
			wantRel: filepath.Join("conversations", "telegram", "alice"),
		},
		{
			name:    "group keyed by group ID not member",
			msgCtx:  gateway.MsgContext{Gateway: "telegram", ExternalID: "alice", GroupID: "fam123", IsGroup: true},
			wantRel: filepath.Join("conversations", "telegram", "fam123"),
		},
		{
			name:    "same user different gateways get different subtrees",
			msgCtx:  gateway.MsgContext{Gateway: "discord", ExternalID: "alice", IsGroup: false},
			wantRel: filepath.Join("conversations", "discord", "alice"),
		},
		{name: "DM ../escape rejected", msgCtx: gateway.MsgContext{Gateway: "telegram", ExternalID: "../etc"}, wantRel: ""},
		{name: "DM absolute path rejected", msgCtx: gateway.MsgContext{Gateway: "telegram", ExternalID: "/etc/passwd"}, wantRel: ""},
		{name: "DM slash rejected", msgCtx: gateway.MsgContext{Gateway: "telegram", ExternalID: "a/b"}, wantRel: ""},
		{name: "group traversal rejected", msgCtx: gateway.MsgContext{Gateway: "telegram", GroupID: "../etc", IsGroup: true}, wantRel: ""},
		{name: "hostile gateway rejected", msgCtx: gateway.MsgContext{Gateway: "tel/egram", ExternalID: "alice"}, wantRel: ""},
		{name: "empty gateway rejected", msgCtx: gateway.MsgContext{ExternalID: "alice"}, wantRel: ""},
		{name: "empty external ID rejected", msgCtx: gateway.MsgContext{Gateway: "telegram", IsGroup: false}, wantRel: ""},
		{name: "empty group ID rejected", msgCtx: gateway.MsgContext{Gateway: "telegram", IsGroup: true}, wantRel: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ConversationRoot(base, tt.msgCtx)
			if tt.wantRel == "" {
				if err == nil {
					t.Fatalf("expected error, got root %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := filepath.Join(base, tt.wantRel)
			if got != want {
				t.Fatalf("ConversationRoot = %q, want %q", got, want)
			}
		})
	}
}
