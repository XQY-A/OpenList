package _115_open

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	stdpath "path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/cmd/flags"
	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"golang.org/x/time/rate"
)

type Open115 struct {
	model.Storage
	Addition
	client     *sdk.Client
	limiter    *rate.Limiter
	parentPath string
	offlineMu  offlineAccountMutex
	accountID  atomic.Int64
}

func (d *Open115) Config() driver.Config {
	return config
}

func (d *Open115) GetAddition() driver.Additional {
	return &d.Addition
}

// onTokenRefreshed persists the rotated token pair. 115 Open refresh tokens are
// single use: once a new one is issued the previous one is rejected, so a lost
// write would leave the storage broken after a restart.
//
// The SDK assigns the response to its own fields before invoking this callback,
// so an empty refresh token in the response would also clear the value used by
// the next refresh request. Restore both states from the addition, which keeps
// the last usable token when the field is missing.
func (d *Open115) onTokenRefreshed(accessToken, refreshToken string) {
	if accessToken != "" {
		d.Addition.AccessToken = accessToken
	}
	if refreshToken != "" {
		d.Addition.RefreshToken = refreshToken
	}
	if d.client != nil {
		d.client.SetAccessToken(d.Addition.AccessToken)
		d.client.SetRefreshToken(d.Addition.RefreshToken)
	}
	op.MustSaveDriverStorage(d)
}

func (d *Open115) Init(ctx context.Context) error {
	if err := d.offlineMu.Lock(ctx); err != nil {
		return err
	}
	defer d.offlineMu.Unlock()
	d.accountID.Store(0)
	if d.Addition.AccessToken == "" && d.Addition.RefreshToken == "" {
		return errors.New("access token or refresh token is required")
	}
	d.client = sdk.New(sdk.WithRefreshToken(d.Addition.RefreshToken),
		sdk.WithAccessToken(d.Addition.AccessToken),
		sdk.WithOnRefreshToken(d.onTokenRefreshed))
	if flags.Debug || flags.Dev {
		d.client.SetDebug(true)
	}
	if d.Addition.AccessToken == "" {
		// Without an access token the SDK would send an unauthenticated request
		// first and only then refresh, surfacing a misleading "40100000 参数错误".
		if _, err := d.client.RefreshToken(ctx); err != nil {
			return err
		}
	}
	userInfo, err := d.client.UserInfo(ctx)
	if err != nil {
		return err
	}
	if userInfo == nil || userInfo.UserID <= 0 {
		return errors.New("115 Open did not return a valid account ID")
	}
	if d.Addition.LimitRate > 0 {
		d.limiter = rate.NewLimiter(rate.Limit(d.Addition.LimitRate), 1)
	}
	if d.PageSize <= 0 {
		d.PageSize = 200
	} else if d.PageSize > 1150 {
		d.PageSize = 1150
	}

	// add parent path
	d.parentPath = "/"
	if d.GetRootId() != d.Config().DefaultRoot {
		folderInfo, err := d.client.GetFolderInfo(ctx, d.GetRootId())
		if err != nil {
			return err
		}

		if folderInfo.FileID != d.Config().DefaultRoot {
			d.parentPath = stdpath.Join(d.parentPath, folderInfo.FileName)
		}

		parentPaths := folderInfo.Paths
		slices.Reverse(parentPaths)
		for _, parentPathInfo := range parentPaths {
			if parentPathInfo.FileID == d.Config().DefaultRoot {
				d.parentPath = stdpath.Join("/", d.parentPath)
			} else {
				d.parentPath = stdpath.Join("/", parentPathInfo.FileName, d.parentPath)
			}
		}
	}
	d.accountID.Store(userInfo.UserID)
	return nil
}

func (d *Open115) WaitLimit(ctx context.Context) error {
	if d.limiter != nil {
		return d.limiter.Wait(ctx)
	}
	return nil
}

func (d *Open115) Drop(ctx context.Context) error {
	// Storage updates call Drop before replacing the addition and running Init.
	// Stop bound offline requests during that gap as well as during Init itself.
	if err := d.offlineMu.Lock(ctx); err != nil {
		return err
	}
	d.accountID.Store(0)
	d.offlineMu.Unlock()
	return nil
}

func (d *Open115) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	var res []model.Obj
	pageSize := int64(d.PageSize)
	offset := int64(0)
	total := int64(-1)
	seen := make(map[string]bool)
	for {
		if err := d.WaitLimit(ctx); err != nil {
			return nil, err
		}
		resp, err := d.client.GetFiles(ctx, &sdk.GetFilesReq{
			CID:    dir.GetID(),
			Limit:  pageSize,
			Offset: offset,
			ASC:    d.Addition.OrderDirection == "asc",
			O:      d.Addition.OrderBy,
			// Cur:     1,
			ShowDir: true,
		})
		if err != nil {
			return nil, err
		}
		if total < 0 {
			total = resp.Count
		}
		if resp.Data == nil || resp.Count != total || resp.Offset != offset || offset+int64(len(resp.Data)) > total || (len(resp.Data) == 0 && offset < total) {
			return nil, errors.New("115 Open returned an incomplete directory listing")
		}
		for _, file := range resp.Data {
			if file.Fid == "" || file.Fn == "" || seen[file.Fid] || (file.Pid != "" && file.Pid != dir.GetID()) {
				return nil, errors.New("115 Open returned an invalid or repeated directory entry")
			}
			seen[file.Fid] = true
			obj := Obj(file)
			res = append(res, &obj)
		}
		offset += int64(len(resp.Data))
		if offset == total {
			break
		}
	}
	return res, nil
}

func (d *Open115) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	var ua string
	if args.Header != nil {
		ua = args.Header.Get("User-Agent")
	}
	if ua == "" {
		ua = base.UserAgent
	}
	obj, ok := file.(*Obj)
	if !ok {
		return nil, fmt.Errorf("can't convert obj")
	}
	pc := obj.Pc
	resp, err := d.client.DownURL(ctx, pc, ua)
	if err != nil {
		return nil, err
	}
	u, ok := resp[obj.GetID()]
	if !ok {
		return nil, fmt.Errorf("can't get link")
	}
	return &model.Link{
		URL: u.URL.URL,
		Header: http.Header{
			"User-Agent": []string{ua},
		},
	}, nil
}

func (d *Open115) Get(ctx context.Context, path string) (model.Obj, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	path = stdpath.Join(d.parentPath, path)
	resp, err := d.client.GetFolderInfoByPath(ctx, path)
	if err != nil {
		// SDK-level "object not found" (empty array response from API)
		if errors.Is(err, sdk.ErrObjectNotFound) {
			return d.getFromParent(ctx, path, "")
		}
		return nil, err
	}
	if resp == nil || resp.FileID == "" {
		return nil, errors.New("115 Open returned an incomplete path lookup")
	}
	obj := &Obj{
		Fid:  resp.FileID,
		Fn:   resp.FileName,
		Fc:   resp.FileCategory,
		Sha1: resp.Sha1,
		Pc:   resp.PickCode,
		FS:   resp.SizeByte,
		Upt:  parseTime(resp.UTime),
		UpPt: parseTime(resp.PTime),
	}
	if !obj.IsDir() && obj.ModTime().Unix() <= 0 {
		return d.getFromParent(ctx, path, obj.GetID())
	}
	return obj, nil
}

func (d *Open115) getFromParent(ctx context.Context, path, id string) (model.Obj, error) {
	path = stdpath.Clean(path)
	parent, name := stdpath.Split(path)
	parent = stdpath.Clean(parent)
	parentID := d.GetRootId()
	if parent != "/" && parent != stdpath.Clean(d.parentPath) {
		if err := d.WaitLimit(ctx); err != nil {
			return nil, err
		}
		parentInfo, err := d.client.GetFolderInfoByPath(ctx, parent)
		if err != nil {
			if !errors.Is(err, sdk.ErrObjectNotFound) {
				return nil, err
			}
			parentObj, err := d.getFromParent(ctx, parent, "")
			if err != nil {
				return nil, err
			}
			parentID = parentObj.GetID()
		} else {
			if parentInfo == nil || parentInfo.FileID == "" {
				return nil, errors.New("115 Open returned an incomplete parent lookup")
			}
			parentID = parentInfo.FileID
		}
	}
	files, err := d.List(ctx, &Obj{Fid: parentID, Fc: "0"}, model.ListArgs{})
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.GetName() == name && (id == "" || file.GetID() == id) {
			return file, nil
		}
	}
	return nil, errs.ObjectNotFound
}

func (d *Open115) MakeDir(ctx context.Context, parentDir model.Obj, dirName string) (model.Obj, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	resp, err := d.client.Mkdir(ctx, parentDir.GetID(), dirName)
	if err != nil {
		return nil, err
	}
	return &Obj{
		Fid:  resp.FileID,
		Pid:  parentDir.GetID(),
		Fn:   dirName,
		Fc:   "0",
		Upt:  time.Now().Unix(),
		Uet:  time.Now().Unix(),
		UpPt: time.Now().Unix(),
	}, nil
}

func (d *Open115) Move(ctx context.Context, srcObj, dstDir model.Obj) error {
	if err := d.WaitLimit(ctx); err != nil {
		return &mutationError{"not_sent", err}
	}
	_, err := d.client.Move(ctx, &sdk.MoveReq{
		FileIDs: srcObj.GetID(),
		ToCid:   dstDir.GetID(),
	})
	return mutationRequestError(err)
}

func (d *Open115) MoveBatch(ctx context.Context, srcObjs []model.Obj, dstDir model.Obj) ([]error, error) {
	results := make([]error, len(srcObjs))
	ids := make([]string, 0, len(srcObjs))
	resultIndices := make(map[string][]int, len(srcObjs))
	for index, srcObj := range srcObjs {
		if _, ok := srcObj.(*Obj); !ok {
			results[index] = fmt.Errorf("can't convert obj")
			continue
		}
		id := srcObj.GetID()
		if id == "" {
			results[index] = fmt.Errorf("file ID is empty")
			continue
		}
		if _, exists := resultIndices[id]; !exists {
			ids = append(ids, id)
		}
		resultIndices[id] = append(resultIndices[id], index)
	}
	if len(ids) == 0 {
		return results, nil
	}
	markIDs := func(remIDs []string, err error) {
		for _, id := range remIDs {
			for _, index := range resultIndices[id] {
				results[index] = err
			}
		}
	}
	for start := 0; start < len(ids); start += open115MoveBatchChunkSize {
		end := min(start+open115MoveBatchChunkSize, len(ids))
		chunkIDs := ids[start:end]
		if err := d.WaitLimit(ctx); err != nil {
			markIDs(ids[start:], &mutationError{"not_sent", err})
			return results, nil
		}
		response, err := d.client.Move(ctx, &sdk.MoveReq{
			FileIDs: strings.Join(chunkIDs, ","),
			ToCid:   dstDir.GetID(),
		})
		if err != nil {
			if start == 0 && end == len(ids) && len(ids) == len(srcObjs) {
				return nil, mutationRequestError(err)
			}
			markIDs(chunkIDs, mutationRequestError(err))
			markIDs(ids[end:], &mutationError{"not_sent", err})
			return results, nil
		}
		moveErrors := moveBatchResponseErrors(response, chunkIDs)
		for _, id := range chunkIDs {
			itemErr := moveErrors[id]
			for _, index := range resultIndices[id] {
				results[index] = itemErr
			}
		}
	}
	return results, nil
}

func (d *Open115) Rename(ctx context.Context, srcObj model.Obj, newName string) (model.Obj, error) {
	if err := d.WaitLimit(ctx); err != nil {
		return nil, err
	}
	_, err := d.client.UpdateFile(ctx, &sdk.UpdateFileReq{
		FileID:   srcObj.GetID(),
		FileName: newName,
	})
	if err != nil {
		return nil, err
	}
	obj, ok := srcObj.(*Obj)
	if ok {
		renamed := *obj
		renamed.Fn = newName
		return &renamed, nil
	}
	return nil, nil
}

func (d *Open115) Copy(ctx context.Context, srcObj, dstDir model.Obj) error {
	if err := d.WaitLimit(ctx); err != nil {
		return err
	}
	_, err := d.client.Copy(ctx, &sdk.CopyReq{
		PID:     dstDir.GetID(),
		FileID:  srcObj.GetID(),
		NoDupli: "1",
	})
	return err
}

func (d *Open115) Remove(ctx context.Context, obj model.Obj) error {
	if err := d.WaitLimit(ctx); err != nil {
		return &mutationError{"not_sent", err}
	}
	_obj, ok := obj.(*Obj)
	if !ok {
		return fmt.Errorf("can't convert obj")
	}
	_, err := d.client.DelFile(ctx, &sdk.DelFileReq{
		FileIDs:  _obj.GetID(),
		ParentID: _obj.Pid,
	})
	return mutationRequestError(err)
}

func (d *Open115) RemoveBatch(ctx context.Context, objs []model.Obj) ([]error, error) {
	results := make([]error, len(objs))
	type deleteGroup struct {
		parentID string
		ids      []string
		indices  map[string][]int
	}
	groups := make([]deleteGroup, 0, len(objs))
	groupByParent := make(map[string]int, len(objs))
	for index, obj := range objs {
		openObj, ok := obj.(*Obj)
		if !ok {
			results[index] = fmt.Errorf("can't convert obj")
			continue
		}
		id := openObj.GetID()
		if id == "" {
			results[index] = fmt.Errorf("file ID is empty")
			continue
		}
		groupIndex, exists := groupByParent[openObj.Pid]
		if !exists {
			groupIndex = len(groups)
			groupByParent[openObj.Pid] = groupIndex
			groups = append(groups, deleteGroup{
				parentID: openObj.Pid,
				indices:  make(map[string][]int),
			})
		}
		group := &groups[groupIndex]
		if _, exists := group.indices[id]; !exists {
			group.ids = append(group.ids, id)
		}
		group.indices[id] = append(group.indices[id], index)
	}
	markUnsubmittedGroups := func(start int, err error) {
		for _, group := range groups[start:] {
			for _, indices := range group.indices {
				for _, index := range indices {
					results[index] = err
				}
			}
		}
	}
	markIDs := func(group deleteGroup, remIDs []string, err error) {
		for _, id := range remIDs {
			for _, index := range group.indices[id] {
				results[index] = err
			}
		}
	}
	for groupIndex, group := range groups {
		for start := 0; start < len(group.ids); start += open115RemoveBatchChunkSize {
			end := min(start+open115RemoveBatchChunkSize, len(group.ids))
			chunkIDs := group.ids[start:end]
			if err := d.WaitLimit(ctx); err != nil {
				markIDs(group, group.ids[start:], &mutationError{"not_sent", err})
				markUnsubmittedGroups(groupIndex+1, &mutationError{"not_sent", err})
				return results, nil
			}
			deletedIDs, err := d.client.DelFile(ctx, &sdk.DelFileReq{
				FileIDs:  strings.Join(chunkIDs, ","),
				ParentID: group.parentID,
			})
			if err != nil {
				markIDs(group, chunkIDs, mutationRequestError(err))
				markIDs(group, group.ids[end:], &mutationError{"not_sent", err})
				markUnsubmittedGroups(groupIndex+1, &mutationError{"not_sent", err})
				return results, nil
			}
			deleteErrors := batchResponseErrorForIDs(chunkIDs, deletedIDs, "deletion")
			for _, id := range chunkIDs {
				itemErr := deleteErrors[id]
				for _, index := range group.indices[id] {
					results[index] = itemErr
				}
			}
		}
	}
	return results, nil
}

func (d *Open115) Put(ctx context.Context, dstDir model.Obj, file model.FileStreamer, up driver.UpdateProgress) error {
	err := d.WaitLimit(ctx)
	if err != nil {
		return err
	}
	sha1 := file.GetHash().GetHash(utils.SHA1)
	if len(sha1) != utils.SHA1.Width {
		_, sha1, err = stream.CacheFullAndHash(file, &up, utils.SHA1)
		if err != nil {
			return err
		}
	}
	const PreHashSize int64 = 128 * utils.KB
	hashSize := PreHashSize
	if file.GetSize() < PreHashSize {
		hashSize = file.GetSize()
	}
	reader, err := file.RangeRead(http_range.Range{Start: 0, Length: hashSize})
	if err != nil {
		return err
	}
	sha1128k, err := utils.HashReader(utils.SHA1, reader)
	if err != nil {
		return err
	}
	// 1. Init
	resp, err := d.client.UploadInit(ctx, &sdk.UploadInitReq{
		FileName: file.GetName(),
		FileSize: file.GetSize(),
		Target:   dstDir.GetID(),
		FileID:   strings.ToUpper(sha1),
		PreID:    strings.ToUpper(sha1128k),
	})
	if err != nil {
		return err
	}
	if resp.Status == 2 {
		up(100)
		return nil
	}
	// 2. two way verify
	if utils.SliceContains([]int{6, 7, 8}, resp.Status) {
		signCheck := strings.Split(resp.SignCheck, "-") //"sign_check": "2392148-2392298" 取2392148-2392298之间的内容(包含2392148、2392298)的sha1
		start, err := strconv.ParseInt(signCheck[0], 10, 64)
		if err != nil {
			return err
		}
		end, err := strconv.ParseInt(signCheck[1], 10, 64)
		if err != nil {
			return err
		}
		reader, err = file.RangeRead(http_range.Range{Start: start, Length: end - start + 1})
		if err != nil {
			return err
		}
		signVal, err := utils.HashReader(utils.SHA1, reader)
		if err != nil {
			return err
		}
		resp, err = d.client.UploadInit(ctx, &sdk.UploadInitReq{
			FileName: file.GetName(),
			FileSize: file.GetSize(),
			Target:   dstDir.GetID(),
			FileID:   strings.ToUpper(sha1),
			PreID:    strings.ToUpper(sha1128k),
			SignKey:  resp.SignKey,
			SignVal:  strings.ToUpper(signVal),
		})
		if err != nil {
			return err
		}
		if resp.Status == 2 {
			up(100)
			return nil
		}
	}
	// 3. get upload token
	tokenResp, err := d.client.UploadGetToken(ctx)
	if err != nil {
		return err
	}
	// 4. upload
	err = d.multpartUpload(ctx, file, up, tokenResp, resp)
	if err != nil {
		return err
	}
	return nil
}

func (d *Open115) GetDetails(ctx context.Context) (*model.StorageDetails, error) {
	userInfo, err := d.client.UserInfo(ctx)
	if err != nil {
		return nil, err
	}
	total, err := ParseInt64(userInfo.RtSpaceInfo.AllTotal.Size)
	if err != nil {
		return nil, err
	}
	used, err := ParseInt64(userInfo.RtSpaceInfo.AllUse.Size)
	if err != nil {
		return nil, err
	}
	return &model.StorageDetails{
		DiskUsage: model.DiskUsage{
			TotalSpace: total,
			UsedSpace:  used,
		},
	}, nil
}

// func (d *Open115) GetArchiveMeta(ctx context.Context, obj model.Obj, args model.ArchiveArgs) (model.ArchiveMeta, error) {
// 	// TODO get archive file meta-info, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) ListArchive(ctx context.Context, obj model.Obj, args model.ArchiveInnerArgs) ([]model.Obj, error) {
// 	// TODO list args.InnerPath in the archive obj, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) Extract(ctx context.Context, obj model.Obj, args model.ArchiveInnerArgs) (*model.Link, error) {
// 	// TODO return link of file args.InnerPath in the archive obj, return errs.NotImplement to use an internal archive tool, optional
// 	return nil, errs.NotImplement
// }

// func (d *Open115) ArchiveDecompress(ctx context.Context, srcObj, dstDir model.Obj, args model.ArchiveDecompressArgs) ([]model.Obj, error) {
// 	// TODO extract args.InnerPath path in the archive srcObj to the dstDir location, optional
// 	// a folder with the same name as the archive file needs to be created to store the extracted results if args.PutIntoNewDir
// 	// return errs.NotImplement to use an internal archive tool
// 	return nil, errs.NotImplement
// }

//func (d *Template) Other(ctx context.Context, args model.OtherArgs) (interface{}, error) {
//	return nil, errs.NotSupport
//}

var _ driver.Driver = (*Open115)(nil)
