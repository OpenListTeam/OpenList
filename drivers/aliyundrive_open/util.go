package aliyundrive_open

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/go-resty/resty/v2"
	log "github.com/sirupsen/logrus"
)

// do others that not defined in Driver interface

func (d *AliyundriveOpen) _refreshToken(ctx context.Context) (string, string, error) {
	if d.UseOnlineAPI && d.APIAddress != "" {
		u := d.APIAddress
		var resp struct {
			RefreshToken string `json:"refresh_token"`
			AccessToken  string `json:"access_token"`
			ErrorMessage string `json:"text"`
		}

		// 根据AlipanType选项设置driver_txt
		driverTxt := "alicloud_qr"
		if d.AlipanType == "alipanTV" {
			driverTxt = "alicloud_tv"
		}
		err := d.wait(ctx, limiterOther)
		if err != nil {
			return "", "", err
		}
		_, err = base.RestyClient.R().
			SetResult(&resp).
			SetQueryParams(map[string]string{
				"refresh_ui": d.RefreshToken,
				"server_use": "true",
				"driver_txt": driverTxt,
			}).
			Get(u)
		if err != nil {
			return "", "", err
		}
		if resp.RefreshToken == "" || resp.AccessToken == "" {
			if resp.ErrorMessage != "" {
				return "", "", fmt.Errorf("failed to refresh token: %s", resp.ErrorMessage)
			}
			return "", "", fmt.Errorf("empty token returned from official API, a wrong refresh token may have been used")
		}
		return resp.RefreshToken, resp.AccessToken, nil
	}
	// 本地刷新逻辑，必须要求 client_id 和 client_secret
	if d.ClientID == "" || d.ClientSecret == "" {
		return "", "", fmt.Errorf("empty ClientID or ClientSecret")
	}
	err := d.wait(ctx, limiterOther)
	if err != nil {
		return "", "", err
	}
	url := API_URL + "/oauth/access_token"
	//var resp base.TokenResp
	var e ErrResp
	res, err := base.RestyClient.R().
		//ForceContentType("application/json").
		SetBody(base.Json{
			"client_id":     d.ClientID,
			"client_secret": d.ClientSecret,
			"grant_type":    "refresh_token",
			"refresh_token": d.RefreshToken,
		}).
		//SetResult(&resp).
		SetError(&e).
		Post(url)
	if err != nil {
		return "", "", err
	}
	log.Debugf("[ali_open] refresh token response: %s", res.String())
	if e.Code != "" {
		return "", "", fmt.Errorf("failed to refresh token: %s", e.Message)
	}
	refresh, access := utils.Json.Get(res.Body(), "refresh_token").ToString(), utils.Json.Get(res.Body(), "access_token").ToString()
	if refresh == "" {
		return "", "", fmt.Errorf("failed to refresh token: refresh token is empty, resp: %s", res.String())
	}
	curSub, err := getSub(d.RefreshToken)
	if err != nil {
		return "", "", err
	}
	newSub, err := getSub(refresh)
	if err != nil {
		return "", "", err
	}
	if curSub != newSub {
		return "", "", errors.New("failed to refresh token: sub not match")
	}
	return refresh, access, nil
}

func getSub(token string) (string, error) {
	segments := strings.Split(token, ".")
	if len(segments) != 3 {
		return "", errors.New("not a jwt token because of invalid segments")
	}
	bs, err := base64.RawStdEncoding.DecodeString(segments[1])
	if err != nil {
		return "", errors.New("failed to decode jwt token")
	}
	return utils.Json.Get(bs, "sub").ToString(), nil
}

func (d *AliyundriveOpen) refreshToken(ctx context.Context, rejected string, group *singleflight.Group[struct{}]) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if group == nil {
		return context.Canceled
	}
	result := group.DoChan(rejected, func() (struct{}, error) {
		d.refreshMu.Lock()
		defer d.refreshMu.Unlock()
		d.tokenMu.RLock()
		current := d.refreshGroup
		changed := current == group && d.AccessToken != rejected
		d.tokenMu.RUnlock()
		if current != group {
			return struct{}{}, context.Canceled
		}
		if changed {
			return struct{}{}, nil
		}
		return struct{}{}, d.exchangeToken(context.WithoutCancel(ctx))
	})
	select {
	case res := <-result:
		return res.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *AliyundriveOpen) exchangeToken(ctx context.Context) error {
	refresh, access, err := d._refreshToken(ctx)
	for i := 0; i < 3; i++ {
		if err == nil {
			break
		} else {
			log.Errorf("[ali_open] failed to refresh token: %s", err)
		}
		refresh, access, err = d._refreshToken(ctx)
	}
	if err != nil {
		return err
	}
	log.Infof("[ali_open] token exchange: %s -> %s", d.RefreshToken, refresh)
	d.tokenMu.Lock()
	d.RefreshToken, d.AccessToken = refresh, access
	d.tokenMu.Unlock()
	op.MustSaveDriverStorage(d)
	return nil
}

type tokenBinding struct {
	mount *singleflight.Group[struct{}]
	owner *singleflight.Group[struct{}]
}

func (d *AliyundriveOpen) request(ctx context.Context, limitTy limiterType, uri, method string, callback base.ReqCallback) ([]byte, error) {
	b, err, _ := d.requestReturnErrResp(ctx, limitTy, uri, method, callback)
	return b, err
}

func (d *AliyundriveOpen) requestReturnErrResp(ctx context.Context, limitTy limiterType, uri, method string, callback base.ReqCallback, retry ...tokenBinding) ([]byte, error, *ErrResp) {
	owner, accessToken, binding := d.tokenSnapshot()
	if len(retry) > 0 && retry[0] != binding {
		return nil, context.Canceled, nil
	}
	req := base.RestyClient.R()
	req.SetHeader("Authorization", "Bearer "+accessToken)
	if method == http.MethodPost {
		req.SetHeader("Content-Type", "application/json")
	}
	if callback != nil {
		d.tokenMu.RLock()
		if d.refreshGroup != binding.mount {
			d.tokenMu.RUnlock()
			return nil, context.Canceled, nil
		}
		callback(req)
		d.tokenMu.RUnlock()
	}
	var e ErrResp
	req.SetError(&e)
	err := d.wait(ctx, limitTy)
	if err != nil {
		return nil, err, nil
	}
	res, err := req.Execute(method, API_URL+uri)
	if err != nil {
		if res != nil {
			log.Errorf("[aliyundrive_open] request error: %s", res.String())
		}
		return nil, err, nil
	}
	if e.Code != "" {
		if len(retry) == 0 && (utils.SliceContains([]string{"AccessTokenInvalid", "AccessTokenExpired", "I400JD"}, e.Code) || accessToken == "") {
			d.tokenMu.RLock()
			current := d.refreshGroup
			d.tokenMu.RUnlock()
			if current != binding.mount {
				return nil, context.Canceled, nil
			}
			if uri == getDriveInfoURI && owner == d {
				err = d.exchangeToken(ctx)
			} else {
				err = owner.refreshToken(ctx, accessToken, binding.owner)
			}
			if err != nil {
				return nil, err, nil
			}
			return d.requestReturnErrResp(ctx, limitTy, uri, method, callback, binding)
		}
		return nil, fmt.Errorf("%s:%s", e.Code, e.Message), &e
	}
	return res.Body(), nil, nil
}

func (d *AliyundriveOpen) list(ctx context.Context, data base.Json) (*Files, error) {
	var resp Files
	_, err := d.request(ctx, limiterList, "/adrive/v1.0/openFile/list", http.MethodPost, func(req *resty.Request) {
		req.SetBody(data).SetResult(&resp)
	})
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (d *AliyundriveOpen) getFiles(ctx context.Context, fileId string) ([]File, error) {
	marker := "first"
	res := make([]File, 0)
	for marker != "" {
		if marker == "first" {
			marker = ""
		}
		data := base.Json{
			"drive_id":        d.DriveId,
			"limit":           200,
			"marker":          marker,
			"order_by":        d.OrderBy,
			"order_direction": d.OrderDirection,
			"parent_file_id":  fileId,
			//"category":              "",
			//"type":                  "",
			//"video_thumbnail_time":  120000,
			//"video_thumbnail_width": 480,
			//"image_thumbnail_width": 480,
		}
		resp, err := d.list(ctx, data)
		if err != nil {
			return nil, err
		}
		marker = resp.NextMarker
		res = append(res, resp.Items...)
	}
	return res, nil
}

func getNowTime() (time.Time, string) {
	nowTime := time.Now()
	nowTimeStr := nowTime.Format("2006-01-02T15:04:05.000Z")
	return nowTime, nowTimeStr
}

func (d *AliyundriveOpen) getAccessToken() string {
	_, token, _ := d.tokenSnapshot()
	return token
}

func (d *AliyundriveOpen) tokenSnapshot() (*AliyundriveOpen, string, tokenBinding) {
	d.tokenMu.RLock()
	ref, group := d.ref, d.refreshGroup
	if ref == nil {
		token := d.AccessToken
		d.tokenMu.RUnlock()
		return d, token, tokenBinding{mount: group, owner: group}
	}
	d.tokenMu.RUnlock()
	owner, token, binding := ref.tokenSnapshot()
	binding.mount = group
	return owner, token, binding
}

// Remove duplicate files with the same name in the given directory path,
// preserving the file with the given skipID if provided
func (d *AliyundriveOpen) removeDuplicateFiles(ctx context.Context, parentPath string, fileName string, skipID string) error {
	// Handle empty path (root directory) case
	if parentPath == "" {
		parentPath = "/"
	}

	// List all files in the parent directory
	files, err := op.List(ctx, d, parentPath, model.ListArgs{})
	if err != nil {
		return err
	}

	// Find all files with the same name
	var duplicates []model.Obj
	for _, file := range files {
		if file.GetName() == fileName && file.GetID() != skipID {
			duplicates = append(duplicates, file)
		}
	}

	// Remove all duplicates files, except the file with the given ID
	for _, file := range duplicates {
		err := d.Remove(ctx, file)
		if err != nil {
			return err
		}
	}

	return nil
}
