package accessops

import "testing"

func TestSortMembers(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		input []MemberView
		want  []string
	}{
		{
			name: "owners lead, whatever order they arrive in",
			input: []MemberView{
				{ID: "m_viewer", Email: "viewer@example.test", Role: "viewer"},
				{ID: "m_owner", Email: "owner@example.test", Role: "owner"},
			},
			want: []string{"m_owner", "m_viewer"},
		},
		{
			name: "already in order is left alone",
			input: []MemberView{
				{ID: "m_owner", Email: "owner@example.test", Role: "owner"},
				{ID: "m_viewer", Email: "viewer@example.test", Role: "viewer"},
			},
			want: []string{"m_owner", "m_viewer"},
		},
		{
			name: "admins sit between owners and everybody else",
			input: []MemberView{
				{ID: "m_member", Email: "a@example.test", Role: "member"},
				{ID: "m_admin", Email: "b@example.test", Role: "admin"},
				{ID: "m_owner", Email: "c@example.test", Role: "owner"},
			},
			want: []string{"m_owner", "m_admin", "m_member"},
		},
		{
			name: "one role orders by email",
			input: []MemberView{
				{ID: "m_c", Email: "carol@example.test", Role: "viewer"},
				{ID: "m_a", Email: "alice@example.test", Role: "viewer"},
				{ID: "m_b", Email: "bob@example.test", Role: "viewer"},
			},
			want: []string{"m_a", "m_b", "m_c"},
		},
		{
			name: "two memberships on one address order by id",
			input: []MemberView{
				{ID: "m_2", Email: "same@example.test", Role: "viewer"},
				{ID: "m_1", Email: "same@example.test", Role: "viewer"},
			},
			want: []string{"m_1", "m_2"},
		},
		{
			name:  "an empty list is an empty list",
			input: []MemberView{},
			want:  []string{},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			sortMembers(test.input)
			got := make([]string, 0, len(test.input))
			for _, member := range test.input {
				got = append(got, member.ID)
			}
			if len(got) != len(test.want) {
				t.Fatalf("order = %v, want %v", got, test.want)
			}
			for index, id := range test.want {
				if got[index] != id {
					t.Fatalf("order = %v, want %v", got, test.want)
				}
			}
		})
	}
}
