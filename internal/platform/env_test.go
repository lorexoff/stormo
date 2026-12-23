package platform

import (
	"slices"
	"testing"
)

func TestJobEnvKeepsOnlyTheList(t *testing.T) {
	kept := []string{"PATH=/bin", "HOME=/h", "USER=u", "LOGNAME=u", "SHELL=/bin/sh", "LANG=C", "LC_ALL=C", "TZ=UTC", "TMPDIR=/tmp",
		"XDG_CACHE_HOME=/c", "JAVA_HOME=/j", "ANDROID_HOME=/a", "ANDROID_SDK_ROOT=/a", "DEVELOPER_DIR=/d", "DOCKER_HOST=x", "DOCKER_CONTEXT=x", "DOCKER_CONFIG=/d", "DOCKER_TLS_VERIFY=1", "DOCKER_CERT_PATH=/c",
		"HTTP_PROXY=p", "HTTPS_PROXY=p", "NO_PROXY=p", "http_proxy=p", "https_proxy=p", "no_proxy=a=b", "SSL_CERT_FILE=f", "SSL_CERT_DIR=d"}
	dropped := []string{"STORMO_HOME=/s", "GIT_DIR=/g", "AWS_SECRET_ACCESS_KEY=k", "PATHS=x", "HOMEBREW=x", "path=x", "LCX=1", "XDGX=1", "PWD=/", "CI=no", "COMPOSE_FILE=x", ""}
	if got := JobEnv(slices.Concat(dropped, kept, dropped)); !slices.Equal(got, kept) {
		t.Fatalf("got %q", got)
	}
}
