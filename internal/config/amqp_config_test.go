package config

import (
	"strings"
	"testing"
)

// TestLoadAMQPAddress: RabbitMQ is optional for the API, but an address that cannot work stops the start
// instead of quietly sending every like straight to MySQL. The address holds a password, so it is never
// repeated in an error, and it cannot be written into the YAML file.
func TestLoadAMQPAddress(t *testing.T) {
	t.Setenv("GOSTREAM_DSN", "test-user:test-password@tcp(127.0.0.1:13306)/config_test")
	t.Setenv("JWT_SECRET", strings.Repeat("j", 32))
	t.Setenv("GOSTREAM_FEED_CURSOR_SECRET", strings.Repeat("f", 32))
	const yaml = `http:
  addr: "127.0.0.1:19080"
storage:
  video_dir: "test-media/videos"
  cover_dir: "test-media/covers"
  chunk_dir: "test-media/chunks"
`
	for _, tc := range []struct {
		name, address, want string
		wantErr             bool
	}{
		{name: "unset"},
		{name: "blank", address: "  "},
		{name: "valid", address: " amqp://gostream:s3cret@rabbitmq:5672/ ", want: "amqp://gostream:s3cret@rabbitmq:5672/"},
		{name: "wrong_scheme", address: "http://gostream:s3cret@rabbitmq:5672/", wantErr: true},
		{name: "no_host", address: "amqp://gostream:s3cret@:5672/", wantErr: true},
		{name: "unparsable", address: "amqp://gostream:s3cret@rabbit mq:5672/%zz", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GOSTREAM_AMQP_URL", tc.address)
			cfg, err := Load(writeConfigFixture(t, yaml))
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "GOSTREAM_AMQP_URL") || strings.Contains(err.Error(), "s3cret") {
					t.Fatalf("want an error that names the variable and not its value, got %v", err)
				}
				return
			}
			if err != nil || cfg.AMQP.URL != tc.want {
				t.Fatalf("got the right address: %t, error %v", cfg.AMQP.URL == tc.want, err)
			}
		})
	}
	t.Setenv("GOSTREAM_AMQP_URL", "")
	if _, err := Load(writeConfigFixture(t, yaml+"amqp:\n  url: amqp://gostream:s3cret@rabbitmq:5672/\n")); err == nil {
		t.Fatal("the YAML file must not carry the address")
	}
}
