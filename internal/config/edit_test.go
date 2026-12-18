package config

import "testing"

func TestSetString(t *testing.T) {
	const url = "http://10.0.0.5:8743"
	for _, tc := range []struct{ name, in, want string }{
		{"no file", "", "[client]\nserver = \"http://10.0.0.5:8743\"\n"},
		{"replace", "# mine\n[client]\nserver   = \"http://old\" # note\ntoken_file = \"t\"\n[node]\nname = \"b\"\n",
			"# mine\n[client]\nserver = \"http://10.0.0.5:8743\"\ntoken_file = \"t\"\n[node]\nname = \"b\"\n"},
		{"replace, no final newline", "[client]\nserver = \"x\"", "[client]\nserver = \"http://10.0.0.5:8743\""},
		{"insert after the header", "[node]\nname = \"b\"\n\n[ client ] # here\ntoken_file = \"t\"\n",
			"[node]\nname = \"b\"\n\n[ client ] # here\nserver = \"http://10.0.0.5:8743\"\ntoken_file = \"t\"\n"},
		{"header is the last line", "[client]", "[client]\nserver = \"http://10.0.0.5:8743\"\n"},
		{"append", "[node]\nname = \"b\"", "[node]\nname = \"b\"\n\n[client]\nserver = \"http://10.0.0.5:8743\"\n"},
		{"same key in another table", "[server]\nserver = 1\n[client.x]\nserver = 2\n",
			"[server]\nserver = 1\n[client.x]\nserver = 2\n\n[client]\nserver = \"http://10.0.0.5:8743\"\n"},
		{"a longer key", "[client]\nservers = 1\n", "[client]\nserver = \"http://10.0.0.5:8743\"\nservers = 1\n"},
	} {
		if got := string(SetString([]byte(tc.in), "client", "server", url)); got != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

func TestUnset(t *testing.T) {
	in := "[node]\nserver = 1\n[client]\ntoken_file = \"t\"\nserver = \"x\"\n# end\n"
	got, ok := Unset([]byte(in), "client", "server")
	if want := "[node]\nserver = 1\n[client]\ntoken_file = \"t\"\n# end\n"; !ok || string(got) != want {
		t.Errorf("got %q %v, want %q", got, ok, want)
	}
	if again, ok := Unset(got, "client", "server"); ok || string(again) != string(got) {
		t.Errorf("unset twice: %q %v", again, ok)
	}
}
