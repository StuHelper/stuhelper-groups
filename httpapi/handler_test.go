package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	g "github.com/StuHelper/stuhelper-groups"
)

func TestMissingRequestSchemaFailsClosed(t *testing.T) {
	r := httptest.NewRequest(http.MethodPut, "/api/v1/groups/g", strings.NewReader("{}"))
	var input g.GroupConfigInput
	if err := decode(httptest.NewRecorder(), r, "MissingInput", &input); !errors.Is(err, g.ErrUnavailable) {
		t.Fatalf("missing schema: %v", err)
	}
}
