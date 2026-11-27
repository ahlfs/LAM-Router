package executor

// Test vectors generated from the 9router reference implementation
// (open-sse/lib/deepseek-pow-hash.js) by workspace/9router-port/pow-vectors.mjs.
// They pin the Go port to byte-identical digests and solver behaviour.

import (
	"encoding/hex"
	"testing"
)

func TestDeepSeekHashV1DigestVectors(t *testing.T) {
	cases := []struct{ prefix, want string }{
		{"", "e594808bc5b7151ac160c6d39a02e0a8e261ed588578403099e3561dc40c26b3"},
		{"a", "910e595ccfd4af1264d04251f7273f7c28badc11e7de64c0e960419f416ed236"},
		{"abc", "f841106c601ce9be9bc38525e90d4178d47f21dd8eb9f238fc55ffaa4ca94506"},
		{"salt_1_0", "529ce209761089a090aff8e41db7baa8b2165a8f9c7b6ad02509c72b5856dcee"},
		{"salt_1_0", "529ce209761089a090aff8e41db7baa8b2165a8f9c7b6ad02509c72b5856dcee"},
		{"salt_1_42", "0ff15e9fb17dc9d3f54e6ba2c04f1fc4beb30eb1c1acbcc1d50fc9c0089c5e7d"},
		{"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", "83b37f61450bade766525ba50e2989c301c7a6e1dea2a3b75a7ea76c95d220ab"},
		{"yyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyyy", "d64717c313c6ddbabebdfc6de1c25ba66f04ff0b9d8f95ad0b1c7acb8fb9e564"},
		{"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", "ebb7809ed138aefd3244bb7c00648fa18273c97c9d9077c6e173c8ef92b5f722"},
		{"DeepSeekHashV1 test vector", "06864cda2d6f46f9366297e38769dbb2604cba0dfd185c1b20a8721e3b24037e"},
	}
	for _, c := range cases {
		got := hex.EncodeToString(dsDigest(c.prefix, ""))
		if got != c.want {
			t.Errorf("digest(prefix=%q) = %s, want %s", c.prefix, got, c.want)
		}
	}
}

func TestDeepSeekHashV1DigestWithNonce(t *testing.T) {
	cases := []struct{ prefix, nonce, want string }{
		{"salt_1_0_", "0", "2e0a23ed1d01a4f2b4e7918f828d557df95f97a99a4a4ce3b2fcab164f2dae16"},
		{"salt_1_0_", "12345", "02bafa10d670467196f77c124225fde4785514ddb140b1d611427095f107689d"},
		{"salt_2_0_", "99999", "5f02d4dddf42e08ab004b00082e00fc0c10216d20e6fe10c108e1c36040a3ef0"},
		{"ab_3_0_", "7", "7e313874cc0effe4d39a11807b6ae5af7d739859c16d2e8a2c29cb5f3e1fae9e"},
	}
	for _, c := range cases {
		got := hex.EncodeToString(dsDigest(c.prefix, c.nonce))
		if got != c.want {
			t.Errorf("digest(prefix=%q, nonce=%q) = %s, want %s", c.prefix, c.nonce, got, c.want)
		}
	}
}

func TestDeepSeekPowSolverRecoversNonce(t *testing.T) {
	cases := []struct {
		prefix     string
		challenge  string
		difficulty int
		want       int
	}{
		{"vsalt0vwrmal4sg6_1800000000_", "fb039a048b8857f6f687c9c25eb861de25f7c7ce54a708ddc143ba54b24cbf16", 5000, 3123},
		{"vsalt1j6yqe7ej7u_1800000977_", "6ae6335770d70d852d9f6fe743a07e093cdcdb2a616796eb0c71fc0619d16a4a", 20000, 4337},
		{"vsalt28wxzmt8puk_1800001954_", "20fd9a790d45578ca5e58c0e14ccef9ba80e5a4fd4399b380844697b296ea390", 50000, 11684},
		{"vsalt37t4yzjx21k_1800002931_", "129c5c8b8553cb27e45f252f571a7b88b681f89a3ce398327c799acd524a9953", 250000, 5517},
		{"vsalt4rdlj9j4yhp_1800003908_", "ea1b26742fd2b94ef42fc9bc5e70a218a0e7f1dd1e9dab35173bdcd4bf615ae2", 5000, 2227},
		{"vsalt5j67ly251ui_1800004885_", "17d074a7dfbdc2df8b1189e254daf53b04384288d4686d1072155f08fcc86119", 20000, 14963},
		{"vsalt6qoku7opw6b_1800005862_", "1fa5c91a098cb4ff82b496fc81306397ec9b6430b89b9f325e5742a6148215f2", 50000, 9198},
		{"vsalt7qj3f4im0y5_1800006839_", "4234a107c545650cd761706cf5d70a2361d9a3608e8a9073e95f3b8a58c99af5", 250000, 108775},
	}
	for _, c := range cases {
		got, err := dsSolvePow(c.prefix, c.challenge, c.difficulty)
		if err != nil {
			t.Fatalf("solve(%q): %v", c.prefix, err)
		}
		if got != c.want {
			t.Errorf("solve(%q) = %d, want %d", c.prefix, got, c.want)
		}
		if got >= 0 {
			if dig := hex.EncodeToString(dsDigest(c.prefix, itoa(got))); dig != c.challenge {
				t.Errorf("solved nonce does not reproduce challenge: got %s want %s", dig, c.challenge)
			}
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
