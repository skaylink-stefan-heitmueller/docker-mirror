package main

import (
	"strconv"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
)

func TestGetSleepTime(t *testing.T) {
	fakeNow := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)

	// Zero
	result := getSleepTime(getTimeAsString(time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)), fakeNow)
	expected := 0 * time.Second
	if result != expected {
		t.Errorf("Expected %s got %s", expected, result)
	}

	// Default
	result = getSleepTime(getTimeAsString(time.Date(2021, 1, 1, 0, 0, 10, 0, time.UTC)), fakeNow)
	expected = 10 * time.Second
	if result != expected {
		t.Errorf("Expected %s got %s", expected, result)
	}

	// Random junk
	result = getSleepTime("random-string-of-rubbish", fakeNow)
	expected = 60 * time.Second
	if result != expected {
		t.Errorf("Expected %s got %s", expected, result)
	}

	// Negative
	result = getSleepTime(getTimeAsString(time.Date(2020, 12, 30, 0, 0, 10, 0, time.UTC)), fakeNow)
	expected = 0 * time.Second
	if result != expected {
		t.Errorf("Expected %s got %s", expected, result)
	}

}

func TestSourceReference(t *testing.T) {
	tests := []struct {
		name string
		repo Repository
		want string
	}{
		{
			name: "docker hub with PrivateRegistry creates the proper repo name",
			repo: Repository{PrivateRegistry: "private-registry-name", Name: "elasticsearch", Host: dockerHub},
			want: "private-registry-name/elasticsearch:latest",
		},
		{
			name: "docker hub without PrivateRegistry uses the plain repo name",
			repo: Repository{Name: "elasticsearch", Host: dockerHub},
			want: "elasticsearch:latest",
		},
		{
			name: "quay",
			repo: Repository{Name: "coreos/etcd", Host: quay},
			want: "quay.io/coreos/etcd:latest",
		},
		{
			name: "gcr",
			repo: Repository{Name: "kubebuilder/kube-rbac-proxy", Host: gcr},
			want: "gcr.io/kubebuilder/kube-rbac-proxy:latest",
		},
		{
			name: "k8s",
			repo: Repository{Name: "pause", Host: k8s},
			want: "k8s.gcr.io/pause:latest",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := mirror{repo: tt.repo, log: log.WithField("test", tt.name)}

			if got := m.sourceReference("latest"); got != tt.want {
				t.Errorf("Expected %q, got %q", tt.want, got)
			}
		})
	}
}

func TestTargetReference(t *testing.T) {
	oldConfig := config
	defer func() { config = oldConfig }()

	config = Config{Target: TargetConfig{Registry: "123456789012.dkr.ecr.us-east-1.amazonaws.com", Prefix: "hub/"}}

	t.Run("uses the global target prefix", func(t *testing.T) {
		m := mirror{repo: Repository{Name: "elasticsearch", Host: dockerHub}, log: log.WithField("test", t.Name())}

		got := m.targetReference("7.10.1")
		want := "123456789012.dkr.ecr.us-east-1.amazonaws.com/hub/elasticsearch:7.10.1"
		if got != want {
			t.Errorf("Expected %q, got %q", want, got)
		}
	})

	t.Run("repository target prefix overrides the global prefix", func(t *testing.T) {
		prefix := "quay/"
		m := mirror{repo: Repository{Name: "coreos/etcd", Host: quay, TargetPrefix: &prefix}, log: log.WithField("test", t.Name())}

		got := m.targetReference("v3.5.0")
		want := "123456789012.dkr.ecr.us-east-1.amazonaws.com/quay/coreos/etcd:v3.5.0"
		if got != want {
			t.Errorf("Expected %q, got %q", want, got)
		}
	})
}

func getTimeAsString(date time.Time) string {
	return strconv.FormatInt(date.Unix(), 10)
}
