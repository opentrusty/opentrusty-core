// Copyright 2026 The OpenTrusty Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package authz

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/opentrusty/opentrusty-core/policy"
	"github.com/opentrusty/opentrusty-core/project"
	"github.com/opentrusty/opentrusty-core/role"
)

// Mock repos
type mockProjectRepo struct {
	project.ProjectRepository
}

func (m *mockProjectRepo) ListByUser(ctx context.Context, userID string) ([]*project.Project, error) {
	return []*project.Project{{ID: "p1", Name: "Project 1"}}, nil
}

type mockRoleRepo struct {
	role.RoleRepository
	roles      map[string]*role.Role
	readErrors map[string]error
	readIDs    []string
}

func (m *mockRoleRepo) GetByID(ctx context.Context, id string) (*role.Role, error) {
	m.readIDs = append(m.readIDs, id)
	if err := m.readErrors[id]; err != nil {
		return nil, err
	}
	r, ok := m.roles[id]
	if !ok {
		return nil, fmt.Errorf("not found")
	}
	return r, nil
}

type mockAssignmentRepo struct {
	role.AssignmentRepository
	assignments []*role.Assignment
}

func (m *mockAssignmentRepo) ListForUser(ctx context.Context, userID string) ([]*role.Assignment, error) {
	var res []*role.Assignment
	for _, a := range m.assignments {
		if a.UserID == userID {
			res = append(res, a)
		}
	}
	return res, nil
}

func TestHasPermission(t *testing.T) {
	adminRole := &role.Role{
		ID:          "role-admin",
		Name:        "admin",
		Scope:       role.ScopePlatform,
		Permissions: role.PlatformAdminPermissions,
	}
	tenantRole := &role.Role{
		ID:          "role-tenant",
		Name:        "editor",
		Scope:       role.ScopeTenant,
		Permissions: []string{"edit:stuff"},
	}

	superAdminRole := &role.Role{
		ID:          "role-super",
		Name:        "super-admin",
		Scope:       role.ScopePlatform,
		Permissions: []string{"*"},
	}

	roleRepo := &mockRoleRepo{
		roles: map[string]*role.Role{
			adminRole.ID:      adminRole,
			superAdminRole.ID: superAdminRole,
			tenantRole.ID:     tenantRole,
		},
	}

	assignmentRepo := &mockAssignmentRepo{
		assignments: []*role.Assignment{
			{UserID: "user-admin", RoleID: adminRole.ID, Scope: role.ScopePlatform},
			{UserID: "user-super", RoleID: superAdminRole.ID, Scope: role.ScopePlatform},
			{UserID: "user-tenant", RoleID: tenantRole.ID, Scope: role.ScopeTenant, ScopeContextID: stringPtr("t1")},
		},
	}

	svc := NewService(&mockProjectRepo{}, roleRepo, assignmentRepo)

	tests := []struct {
		name       string
		userID     string
		scope      role.Scope
		contextID  *string
		permission string
		want       bool
	}{
		{
			name:       "platform admin has platform management permission",
			userID:     "user-admin",
			scope:      role.ScopePlatform,
			permission: "platform:manage_tenants",
			want:       true,
		},
		{
			name:       "platform admin has platform management permission even at tenant scope (override)",
			userID:     "user-admin",
			scope:      role.ScopeTenant,
			contextID:  stringPtr("any-tenant"),
			permission: "platform:manage_tenants",
			want:       true,
		},
		{
			name:       "platform admin lacks tenant user management permission (restriction)",
			userID:     "user-admin",
			scope:      role.ScopeTenant,
			contextID:  stringPtr("t1"),
			permission: "tenant:manage_users",
			want:       false,
		},
		{
			name:       "platform super-admin with wildcard is STILL restricted from tenant user management",
			userID:     "user-super",
			scope:      role.ScopeTenant,
			contextID:  stringPtr("t1"),
			permission: "tenant:manage_users",
			want:       false,
		},
		{
			name:       "platform super-admin with wildcard can manage tenants",
			userID:     "user-super",
			scope:      role.ScopePlatform,
			permission: "platform:manage_tenants",
			want:       true,
		},
		{
			name:       "tenant editor has specific permission in context",
			userID:     "user-tenant",
			scope:      role.ScopeTenant,
			contextID:  stringPtr("t1"),
			permission: "edit:stuff",
			want:       true,
		},
		{
			name:       "tenant editor lacks permission in wrong context",
			userID:     "user-tenant",
			scope:      role.ScopeTenant,
			contextID:  stringPtr("t2"),
			permission: "edit:stuff",
			want:       false,
		},
		{
			name:       "tenant editor lacks wrong permission",
			userID:     "user-tenant",
			scope:      role.ScopeTenant,
			contextID:  stringPtr("t1"),
			permission: "delete:stuff",
			want:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := svc.HasPermission(context.Background(), tt.userID, tt.scope, tt.contextID, tt.permission)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("HasPermission() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHasPermissionRoleReadFailures(t *testing.T) {
	readErr := errors.New("role database unavailable")
	tests := []struct {
		name        string
		roleIDs     []string
		readErr     error
		wantReadIDs []string
	}{
		{"read error without a grant", []string{"broken"}, readErr, []string{"broken"}},
		{"read error before a grant stops immediately", []string{"broken", "allow"}, readErr, []string{"broken"}},
		{"read error after a grant", []string{"allow", "broken"}, readErr, []string{"allow", "broken"}},
		{"read error after a wildcard grant", []string{"wildcard", "broken"}, readErr, []string{"wildcard", "broken"}},
		{"nil role without a grant", []string{"broken"}, nil, []string{"broken"}},
		{"nil role before a grant stops immediately", []string{"broken", "allow"}, nil, []string{"broken"}},
		{"nil role after a grant", []string{"allow", "broken"}, nil, []string{"allow", "broken"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("HasPermission panicked instead of returning a role-read error: %v", p)
				}
			}()
			roleRepo := &mockRoleRepo{
				roles: map[string]*role.Role{
					"allow":    {ID: "allow", Name: "editor", Permissions: []string{"edit:stuff"}},
					"wildcard": {ID: "wildcard", Name: "owner", Permissions: []string{"*"}},
					"broken":   nil,
				},
				readErrors: map[string]error{"broken": tt.readErr},
			}
			assignmentRepo := &mockAssignmentRepo{}
			for _, id := range tt.roleIDs {
				assignmentRepo.assignments = append(assignmentRepo.assignments, &role.Assignment{
					UserID: "user", RoleID: id, Scope: role.ScopeTenant, ScopeContextID: stringPtr("t1"),
				})
			}
			svc := NewService(nil, roleRepo, assignmentRepo)

			got, err := svc.HasPermission(context.Background(), "user", role.ScopeTenant, stringPtr("t1"), "edit:stuff")
			if got || err == nil {
				t.Errorf("HasPermission() = (%v, %v), want (false, role-read error)", got, err)
			} else {
				if !strings.Contains(err.Error(), "broken") {
					t.Errorf("error %q does not identify the assigned role", err)
				}
				if tt.readErr != nil {
					if !errors.Is(err, tt.readErr) || err == tt.readErr {
						t.Errorf("error %v must wrap the repository error %v", err, tt.readErr)
					}
				} else if !strings.Contains(err.Error(), "inconsistent") {
					t.Errorf("nil role must report inconsistent data, got %v", err)
				}
			}
			if !reflect.DeepEqual(roleRepo.readIDs, tt.wantReadIDs) {
				t.Errorf("role reads = %v, want %v", roleRepo.readIDs, tt.wantReadIDs)
			}
		})
	}
}

func TestHasPermissionReadsAllMatchingRoles(t *testing.T) {
	for _, tt := range []struct {
		name        string
		permissions []string
		want        bool
	}{
		{"exact grant", []string{"edit:stuff"}, true},
		{"wildcard grant", []string{"*"}, true},
		{"no grant", nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			roleRepo := &mockRoleRepo{roles: map[string]*role.Role{
				"first": {ID: "first", Name: "first", Permissions: tt.permissions},
				"last":  {ID: "last", Name: "last", Permissions: []string{"view:stuff"}},
			}}
			assignmentRepo := &mockAssignmentRepo{assignments: []*role.Assignment{
				{UserID: "user", RoleID: "first", Scope: role.ScopeTenant, ScopeContextID: stringPtr("t1")},
				{UserID: "user", RoleID: "last", Scope: role.ScopeTenant, ScopeContextID: stringPtr("t1")},
			}}
			svc := NewService(nil, roleRepo, assignmentRepo)
			got, err := svc.HasPermission(context.Background(), "user", role.ScopeTenant, stringPtr("t1"), "edit:stuff")
			if got != tt.want || err != nil {
				t.Errorf("HasPermission() = (%v, %v), want (%v, nil)", got, err, tt.want)
			}
			if want := []string{"first", "last"}; !reflect.DeepEqual(roleRepo.readIDs, want) {
				t.Errorf("role reads = %v, want %v", roleRepo.readIDs, want)
			}
		})
	}
}

func TestHasPermissionSkipsUnmatchedRoleReads(t *testing.T) {
	tests := []struct {
		name              string
		scope             role.Scope
		contextID         *string
		assignmentScope   role.Scope
		assignmentContext *string
		grant             bool
	}{
		{"other tenant with valid grant", role.ScopeTenant, stringPtr("t1"), role.ScopeTenant, stringPtr("t2"), true},
		{"other client with valid grant", role.ScopeClient, stringPtr("c1"), role.ScopeClient, stringPtr("c2"), true},
		{"client role cannot match tenant scope", role.ScopeTenant, stringPtr("same"), role.ScopeClient, stringPtr("same"), true},
		{"tenant role cannot match client scope", role.ScopeClient, stringPtr("same"), role.ScopeTenant, stringPtr("same"), true},
		{"missing requested tenant context", role.ScopeTenant, nil, role.ScopeTenant, stringPtr("t1"), false},
		{"missing assigned tenant context", role.ScopeTenant, stringPtr("t1"), role.ScopeTenant, nil, false},
		{"both tenant contexts missing", role.ScopeTenant, nil, role.ScopeTenant, nil, false},
		{"missing requested client context", role.ScopeClient, nil, role.ScopeClient, stringPtr("c1"), false},
		{"missing assigned client context", role.ScopeClient, stringPtr("c1"), role.ScopeClient, nil, false},
		{"both client contexts missing", role.ScopeClient, nil, role.ScopeClient, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roleRepo := &mockRoleRepo{
				roles:      map[string]*role.Role{"allow": {ID: "allow", Name: "editor", Scope: tt.scope, Permissions: []string{"edit:stuff"}}},
				readErrors: map[string]error{"unmatched": errors.New("unmatched role must not be read")},
			}
			assignmentRepo := &mockAssignmentRepo{assignments: []*role.Assignment{
				{UserID: "user", RoleID: "unmatched", Scope: tt.assignmentScope, ScopeContextID: tt.assignmentContext},
			}}
			var wantReads []string
			if tt.grant {
				assignmentRepo.assignments = append(assignmentRepo.assignments, &role.Assignment{
					UserID: "user", RoleID: "allow", Scope: tt.scope, ScopeContextID: tt.contextID,
				})
				wantReads = []string{"allow"}
			}
			svc := NewService(nil, roleRepo, assignmentRepo)
			got, err := svc.HasPermission(context.Background(), "user", tt.scope, tt.contextID, "edit:stuff")
			if got != tt.grant || err != nil {
				t.Errorf("HasPermission() = (%v, %v), want (%v, nil)", got, err, tt.grant)
			}
			if !reflect.DeepEqual(roleRepo.readIDs, wantReads) {
				t.Errorf("role reads = %v, want %v", roleRepo.readIDs, wantReads)
			}
		})
	}
}

func TestHasPermissionPlatformRestrictions(t *testing.T) {
	for _, permission := range []string{policy.PermTenantManageUsers, policy.PermTenantViewUsers} {
		for _, grant := range []string{permission, "*"} {
			t.Run(permission+"/"+grant, func(t *testing.T) {
				roleRepo := &mockRoleRepo{roles: map[string]*role.Role{
					"platform": {ID: "platform", Name: "platform", Scope: role.ScopePlatform, Permissions: []string{grant}},
				}}
				assignmentRepo := &mockAssignmentRepo{assignments: []*role.Assignment{
					{UserID: "user", RoleID: "platform", Scope: role.ScopePlatform},
				}}
				svc := NewService(nil, roleRepo, assignmentRepo)
				got, err := svc.HasPermission(context.Background(), "user", role.ScopeTenant, stringPtr("t1"), permission)
				if got || err != nil {
					t.Errorf("HasPermission() = (%v, %v), want (false, nil)", got, err)
				}
			})
		}
	}
}

func TestHasPermissionWithoutAssignments(t *testing.T) {
	roleRepo := &mockRoleRepo{}
	svc := NewService(nil, roleRepo, &mockAssignmentRepo{})
	got, err := svc.HasPermission(context.Background(), "user", role.ScopeTenant, stringPtr("t1"), "edit:stuff")
	if got || err != nil {
		t.Errorf("HasPermission() = (%v, %v), want (false, nil)", got, err)
	}
	if len(roleRepo.readIDs) != 0 {
		t.Errorf("unexpected role reads: %v", roleRepo.readIDs)
	}
}

func stringPtr(s string) *string {
	return &s
}
