// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package cube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/db/models"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/volume/plugin"
)

type fakeContentSigner struct {
	*fakeControllerPlugin
	got    plugin.ContentRequest
	result *plugin.ContentURLs
	err    error
}

func (f *fakeContentSigner) SignContent(_ context.Context, volumeID, privateData string, req plugin.ContentRequest) (*plugin.ContentURLs, error) {
	f.got = req
	return f.result, f.err
}

func TestVolumeContentURL(t *testing.T) {
	r, db, _ := newVolumeTestEngine(t)
	signer := &fakeContentSigner{fakeControllerPlugin: newFakeControllerPlugin("fake-sign")}
	plugin.Register(signer)
	t.Cleanup(func() { plugin.UnregisterForTest(signer.Name()) })
	for _, rec := range []models.VolumeRecord{
		{VolumeID: "vol", Name: "vol", Driver: "fake-sign"},
		{VolumeID: "plain", Name: "plain", Driver: "fake-vol"},
		{VolumeID: "gone", Name: "gone", Driver: "fake-sign", Deleting: true},
	} {
		require.NoError(t, db.Create(&rec).Error)
	}
	valid := func() *plugin.ContentURLs {
		return &plugin.ContentURLs{URLs: map[string]string{"file": "https://s3.example.com/b/k?sig"}, ExpiresAt: time.Now().Add(time.Minute).Unix()}
	}

	for _, tc := range []struct {
		name, volume, body string
		result             *plugin.ContentURLs
		err                error
		code               errorcode.ErrorCode
	}{
		{name: "read", volume: "vol", body: `{"op":"read","path":"/a/b.txt"}`, result: valid(), code: 0},
		{name: "unsupported driver", volume: "plain", body: `{"op":"read","path":"/a"}`, code: errorcode.ErrorCode_NotImplemented},
		{name: "missing volume", volume: "nope", body: `{"op":"read","path":"/a"}`, code: errorcode.ErrorCode_NotFound},
		{name: "deleting volume", volume: "gone", body: `{"op":"read","path":"/a"}`, code: errorcode.ErrorCode_NotFound},
		{name: "traversal", volume: "vol", body: `{"op":"read","path":"/a/../b"}`, code: errorcode.ErrorCode_MasterParamsError},
		{name: "read root", volume: "vol", body: `{"op":"read","path":"/"}`, code: errorcode.ErrorCode_MasterParamsError},
		{name: "write op", volume: "vol", body: `{"op":"write","path":"/a"}`, code: errorcode.ErrorCode_MasterParamsError},
		{name: "plugin error", volume: "vol", body: `{"op":"read","path":"/a"}`, err: errors.New("boom"), code: errorcode.ErrorCode_MasterInternalError},
		{name: "plugin without presign", volume: "vol", body: `{"op":"read","path":"/a"}`, err: fmt.Errorf("rpc: %w", plugin.ErrContentUnsupported), code: errorcode.ErrorCode_NotImplemented},
		{name: "expired", volume: "vol", body: `{"op":"read","path":"/a"}`, result: &plugin.ContentURLs{URLs: valid().URLs, ExpiresAt: 1}, code: errorcode.ErrorCode_MasterInternalError},
		{name: "missing url", volume: "vol", body: `{"op":"list","path":"/"}`, result: valid(), code: errorcode.ErrorCode_MasterInternalError},
		{name: "signers busy", volume: "vol", body: `{"op":"read","path":"/a"}`, result: valid(), code: errorcode.ErrorCode_TooManyRequests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signer.result, signer.err = tc.result, tc.err
			if tc.code == errorcode.ErrorCode_TooManyRequests {
				for range cap(volumeContentSigners) {
					volumeContentSigners <- struct{}{}
				}
				defer func() {
					for range cap(volumeContentSigners) {
						<-volumeContentSigners
					}
				}()
			}
			req := httptest.NewRequest(http.MethodPost, "/cube/volume/"+tc.volume+"/content-url", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			var res struct {
				Ret struct {
					RetCode int `json:"ret_code"`
				} `json:"ret"`
				URLs map[string]string `json:"urls"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
			require.Equal(t, int(tc.code), res.Ret.RetCode, w.Body.String())
			if tc.code == 0 {
				require.Equal(t, "a/b.txt", signer.got.Path)
				require.Equal(t, "https://s3.example.com/b/k?sig", res.URLs["file"])
				require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			}
		})
	}
}
