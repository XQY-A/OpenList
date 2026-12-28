package op

import (
	"context"
	"net/url"
	stdpath "path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
	"github.com/bmatcuk/doublestar/v4"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"golang.org/x/time/rate"
)

var listG singleflight.Group[[]model.Obj]

// List files in storage, not contains virtual file
func List(ctx context.Context, storage driver.Driver, path string, args model.ListArgs) ([]model.Obj, error) {
	return list(ctx, storage, path, args, nil)
}

func list(ctx context.Context, storage driver.Driver, path string, args model.ListArgs, resultValidator func([]model.Obj) error) ([]model.Obj, error) {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	path = utils.FixAndCleanPath(path)
	log.Debugf("op.List %s", path)
	key := Key(storage, path)
	if !args.Refresh {
		if dirCache, exists := Cache.dirCache.Get(key); exists {
			log.Debugf("use cache when list %s", path)
			objs := dirCache.GetSortedObjects(storage)
			if resultValidator != nil {
				if err := resultValidator(objs); err == nil {
					return objs, nil
				}
			} else {
				return objs, nil
			}
		}
	}

	flightKey := key
	if args.Refresh {
		flightKey += "\x00refresh"
	}
	if base, ok := ctx.Value(conf.ThumbnailBaseURLKey).(*url.URL); ok && storage.Config().NoCache {
		flightKey += ":" + strconv.Quote(base.String())
	}
	objs, err, _ := listG.Do(flightKey, func() ([]model.Obj, error) {
		dir, err := moveDirectory(ctx, storage, path)
		if err != nil {
			return nil, errors.WithMessage(err, "failed get dir")
		}
		log.Debugf("list dir: %+v", dir)
		if !dir.IsDir() {
			return nil, errors.WithStack(errs.NotFolder)
		}
		files, err := storage.List(ctx, dir, args)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to list objs")
		}
		// warp obj name
		wrapObjsName(storage, files)
		// sort objs
		if storage.Config().LocalSort {
			model.SortFiles(files, storage.GetStorage().OrderBy, storage.GetStorage().OrderDirection)
		}
		model.ExtractFolder(files, storage.GetStorage().ExtractFolder)

		if !args.SkipHook {
			// call hooks
			go func(reqPath string, files []model.Obj) {
				HandleObjsUpdateHook(context.WithoutCancel(ctx), reqPath, files)
			}(utils.GetFullPath(storage.GetStorage().MountPath, path), files)
		}

		if !storage.Config().NoCache {
			if len(files) > 0 {
				log.Debugf("set cache: %s => %+v", key, files)

				ttl := storage.GetStorage().CacheExpiration

				customCachePolicies := storage.GetStorage().CustomCachePolicies
				if len(customCachePolicies) > 0 {
					for configPolicy := range strings.SplitSeq(customCachePolicies, "\n") {
						pattern, ttlstr, ok := strings.Cut(strings.TrimSpace(configPolicy), ":")
						if !ok {
							log.Warnf("Malformed custom cache policy entry: %s in storage %s for path %s. Expected format: pattern:ttl", configPolicy, storage.GetStorage().MountPath, path)
							continue
						}
						if match, err1 := doublestar.Match(pattern, path); err1 != nil {
							log.Warnf("Invalid glob pattern in custom cache policy: %s, error: %v", pattern, err1)
							continue
						} else if !match {
							continue
						}

						if configTtl, err1 := strconv.ParseInt(ttlstr, 10, 64); err1 == nil {
							ttl = int(configTtl)
							break
						}
					}
				}

				duration := time.Minute * time.Duration(ttl)
				Cache.dirCache.SetWithTTL(key, newDirectoryCache(files), duration)
			} else {
				log.Debugf("del cache: %s", key)
				Cache.deleteDirectoryTree(key)
			}
		}
		return files, nil
	})
	if err != nil {
		return nil, err
	}
	if resultValidator != nil {
		if err := resultValidator(objs); err != nil {
			return nil, err
		}
	}
	return objs, nil
}

// Get object from list of files
func Get(ctx context.Context, storage driver.Driver, path string, excludeTempObj ...bool) (model.Obj, error) {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	path = utils.FixAndCleanPath(path)
	log.Debugf("op.Get %s", path)

	// is root folder
	if path == "/" {
		if getRooter, ok := storage.(driver.GetRooter); ok {
			rootObj, err := getRooter.GetRoot(ctx)
			if err != nil {
				return nil, errors.WithMessage(err, "failed get root obj")
			}
			return rootObj, nil
		}
		switch r := storage.(type) {
		case driver.IRootId:
			return &model.Object{
				ID:       r.GetRootId(),
				Name:     RootName,
				Modified: storage.GetStorage().Modified,
				IsFolder: true,
				Mask:     model.Locked,
			}, nil
		case driver.IRootPath:
			return &model.Object{
				Path:     r.GetRootPath(),
				Name:     RootName,
				Modified: storage.GetStorage().Modified,
				Mask:     model.Locked,
				IsFolder: true,
			}, nil
		}
		return nil, errors.New("please implement GetRooter or IRootPath or IRootId interface")
	}

	// try get from cache first
	dir, name := stdpath.Split(path)
	dirCache, dirCacheExists := Cache.dirCache.Get(Key(storage, dir))
	refreshList := false
	excludeTemp := utils.IsBool(excludeTempObj...)
	if dirCacheExists {
		files := dirCache.GetSortedObjects(storage)
		for _, f := range files {
			if f.GetName() == name {
				if excludeTemp && model.ObjHasMask(f, model.Temp) {
					refreshList = true
					break
				}
				return f, nil
			}
		}
	}

	// get the obj directly without list so that we can reduce the io
	if g, ok := storage.(driver.Getter); ok {
		obj, err := g.Get(ctx, path)
		if err == nil {
			return obj, nil
		}
		if !errs.IsNotImplementError(err) && !errs.IsNotSupportError(err) {
			return nil, errors.WithMessage(err, "failed to get obj")
		}
	}

	if !dirCacheExists || refreshList {
		var obj model.Obj
		_, err := list(ctx, storage, dir, model.ListArgs{Refresh: refreshList}, func(objs []model.Obj) error {
			for _, f := range objs {
				if f.GetName() == name {
					if excludeTemp && model.ObjHasMask(f, model.Temp) {
						return errs.ObjectNotFound
					}
					obj = f
					return nil
				}
			}
			return nil
		})
		if obj != nil {
			return obj, nil
		}
		// A file in the parent path means the object is missing, not a failed listing.
		if err != nil && !errs.IsNotFoundError(err) && !errors.Is(errors.Cause(err), errs.NotFolder) {
			return nil, errors.WithMessage(err, "failed to get obj")
		}
	}
	log.Debugf("cant find obj with name: %s", name)
	return nil, errors.WithStack(errs.ObjectNotFound)
}

func GetUnwrap(ctx context.Context, storage driver.Driver, path string) (model.Obj, error) {
	obj, err := Get(ctx, storage, path, true)
	if err != nil {
		return nil, err
	}
	return model.UnwrapObjName(obj), err
}

var linkG = singleflight.Group[*objWithLink]{}

// Link get link, if is an url. should have an expiry time
func Link(ctx context.Context, storage driver.Driver, path string, args model.LinkArgs) (*model.Link, model.Obj, error) {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return nil, nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}

	mode := storage.Config().LinkCacheMode
	if mode == -1 {
		mode = storage.(driver.LinkCacheModeResolver).ResolveLinkCacheMode(path)
	}
	typeKey := "proxy/" + args.Type
	if args.Redirect {
		typeKey = "redirect/" + args.Type
	}
	if mode&driver.LinkCacheIP != 0 {
		typeKey += "/" + args.IP
	}
	if mode&driver.LinkCacheUA != 0 {
		typeKey += "/" + args.Header.Get("User-Agent")
	}
	key := Key(storage, path)
	if ol, exists := Cache.linkCache.GetType(key, typeKey); exists {
		if ol.acquire() {
			return ol.link, ol.obj, nil
		}
	}

	fn := func() (*objWithLink, error) {
		file, err := GetUnwrap(ctx, storage, path)
		if err != nil {
			return nil, errors.WithMessage(err, "failed to get file")
		}
		if file.IsDir() {
			return nil, errors.WithStack(errs.NotFile)
		}

		link, err := storage.Link(ctx, file, args)
		if err != nil {
			return nil, errors.Wrapf(err, "failed get link")
		}
		ol, err := admitLink(link, file)
		if err != nil {
			return nil, err
		}
		if ol.policy.expiration != nil {
			Cache.linkCache.SetTypeWithTTL(key, typeKey, ol, *ol.policy.expiration)
		} else {
			Cache.linkCache.SetTypeWithExpirable(key, typeKey, ol, &link.SyncClosers)
		}
		return ol, nil
	}
	for {
		ol, err, _ := linkG.Do(key+"/"+typeKey, fn)
		if err != nil {
			return nil, nil, err
		}
		if ol.acquire() {
			return ol.link, ol.obj, nil
		}
	}
}

// Other api
func Other(ctx context.Context, storage driver.Driver, args model.FsOtherArgs) (any, error) {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	o, ok := storage.(driver.Other)
	if !ok {
		return nil, errs.NotImplement
	}
	obj, err := GetUnwrap(ctx, storage, args.Path)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to get obj")
	}
	return o.Other(ctx, model.OtherArgs{
		Obj:    obj,
		Method: args.Method,
		Data:   args.Data,
	})
}

var mkdirG singleflight.Group[any]

func MakeDir(ctx context.Context, storage driver.Driver, path string) error {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	path = utils.FixAndCleanPath(path)
	key := Key(storage, path)
	_, err, _ := mkdirG.Do(key, func() (any, error) {
		// check if dir exists
		f, err := Get(ctx, storage, path)
		if err == nil {
			if f.IsDir() {
				return nil, nil
			}
			return nil, errors.New("file exists")
		}
		if !errs.IsObjectNotFound(err) {
			return nil, errors.WithMessage(err, "failed to check if dir exists")
		}
		parentPath, dirName := stdpath.Split(path)
		if err = MakeDir(ctx, storage, parentPath); err != nil {
			return nil, errors.WithMessagef(err, "failed to make parent dir [%s]", parentPath)
		}
		parentDir, err := GetUnwrap(ctx, storage, parentPath)
		// this should not happen
		if err != nil {
			return nil, errors.WithMessagef(err, "failed to get parent dir [%s]", parentPath)
		}
		if !parentDir.IsDir() {
			return nil, errs.NotFolder
		}
		if model.ObjHasMask(parentDir, model.NoWrite) {
			return nil, errors.WithStack(errs.PermissionDenied)
		}

		var newObj model.Obj
		switch s := storage.(type) {
		case driver.MkdirResult:
			newObj, err = s.MakeDir(ctx, parentDir, dirName)
		case driver.Mkdir:
			err = s.MakeDir(ctx, parentDir, dirName)
		default:
			return nil, errs.NotImplement
		}
		if err != nil && !errs.IsObjectAlreadyExists(err) {
			return nil, errors.WithStack(err)
		}
		if storage.Config().NoCache {
			return nil, nil
		}
		if dirCache, exist := Cache.dirCache.Get(Key(storage, parentPath)); exist {
			if newObj == nil {
				t := time.Now()
				newObj = &model.Object{
					Name:     dirName,
					IsFolder: true,
					Modified: t,
					Ctime:    t,
					Mask:     model.Temp,
				}
			}
			dirCache.UpdateObject("", wrapObjName(storage, newObj))
		}
		return nil, nil
	})
	return err
}

func Move(ctx context.Context, storage driver.Driver, srcPath, dstDirPath string) error {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	srcPath = utils.FixAndCleanPath(srcPath)
	if utils.PathEqual(srcPath, "/") {
		return errors.New("move root folder is not allowed")
	}
	srcDirPath := stdpath.Dir(srcPath)
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	if dstDirPath == srcDirPath {
		return errors.New("move in place")
	}
	srcRawObj, err := Get(ctx, storage, srcPath, true)
	if err != nil {
		return errors.WithMessage(err, "failed to get src object")
	}
	if model.ObjHasMask(srcRawObj, model.NoMove) {
		return errors.WithStack(errs.PermissionDenied)
	}
	srcObj := model.UnwrapObjName(srcRawObj)
	dstDir, err := moveDirectory(ctx, storage, dstDirPath)
	if err != nil {
		return errors.WithMessage(err, "failed to get dst dir")
	}
	if model.ObjHasMask(dstDir, model.NoWrite) {
		return errors.WithStack(errs.PermissionDenied)
	}

	var newObj model.Obj
	switch s := storage.(type) {
	case driver.MoveResult:
		newObj, err = s.Move(ctx, srcObj, dstDir)
	case driver.Move:
		err = s.Move(ctx, srcObj, dstDir)
	default:
		err = errs.NotImplement
	}
	if err != nil {
		return errors.WithStack(err)
	}

	recordMoveSuccess(ctx, storage, srcDirPath, dstDirPath, srcRawObj, srcObj, newObj)
	return nil
}

func recordMoveSuccess(ctx context.Context, storage driver.Driver, srcDirPath, dstDirPath string, srcRawObj, srcObj, newObj model.Obj) {
	dstKey := Key(storage, dstDirPath)
	Cache.removeDirectoryObject(storage, srcDirPath, srcRawObj)
	if !srcRawObj.IsDir() {
		Cache.linkCache.DeleteKey(stdpath.Join(dstKey, srcRawObj.GetName()))
	}
	if !storage.Config().NoCache {
		if cache, exist := Cache.dirCache.Get(dstKey); exist {
			if newObj == nil {
				newObj = &model.ObjWrapMask{Obj: srcRawObj, Mask: model.Temp}
			} else {
				newObj = wrapObjName(storage, newObj)
			}
			cache.UpdateObject(srcRawObj.GetName(), newObj)
		}
	}

	if ctx.Value(conf.SkipHookKey) != nil || !needHandleObjsUpdateHook() {
		return
	}
	if !srcObj.IsDir() {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
	} else {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, stdpath.Join(dstDirPath, srcObj.GetName()), true)
	}
}

type moveDestinationKey struct{}

type moveDestination struct {
	storage driver.Driver
	path    string
	dir     model.Obj
}

func moveDirectory(ctx context.Context, storage driver.Driver, path string) (model.Obj, error) {
	if destination, ok := ctx.Value(moveDestinationKey{}).(moveDestination); ok && destination.path == path {
		if destination.storage.GetStorage() != storage.GetStorage() {
			return nil, errors.New("move destination storage changed")
		}
		return destination.dir, nil
	}
	return GetUnwrap(ctx, storage, path)
}

func PrepareMoveDestination(ctx context.Context, directory string) (context.Context, map[string]bool, error) {
	candidates := getStoragesByPath(directory)
	if len(candidates) == 0 || candidates[0].Config().Name != "115 Open" {
		return ctx, nil, nil
	}
	storage, actual, err := GetStorageAndActualPath(directory)
	if err != nil {
		return ctx, nil, err
	}
	dir, err := GetUnwrap(ctx, storage, actual)
	if err != nil {
		return ctx, nil, err
	}
	if model.ObjHasMask(dir, model.NoWrite) {
		return ctx, nil, errs.PermissionDenied
	}
	ctx = context.WithValue(ctx, moveDestinationKey{}, moveDestination{storage, actual, dir})
	entries, err := freshBatchDirectory(ctx, storage, actual)
	if err != nil {
		return ctx, nil, err
	}
	names := make(map[string]bool, len(entries))
	for name := range entries {
		names[name] = true
	}
	return ctx, names, nil
}

func HasVirtualBatchSource(directory string, names []string) bool {
	storages := getStoragesByPath(directory)
	if len(storages) == 0 || storages[0].Config().Name != "115 Open" {
		return false
	}
	for _, virtual := range GetStorageVirtualFilesByPath(directory) {
		if slices.Contains(names, virtual.GetName()) {
			return true
		}
	}
	return false
}

func batchSourceLookup(ctx context.Context, storage driver.Driver) func(string) (model.Obj, error) {
	if storage.Config().Name != "115 Open" {
		return func(name string) (model.Obj, error) { return Get(ctx, storage, name, true) }
	}
	type directory struct {
		entries map[string]model.Obj
		err     error
	}
	directories := make(map[string]directory)
	return func(name string) (model.Obj, error) {
		parent := stdpath.Dir(name)
		listing, loaded := directories[parent]
		if !loaded {
			listing.entries, listing.err = freshBatchDirectory(ctx, storage, parent)
			directories[parent] = listing
		}
		if listing.err != nil {
			return nil, listing.err
		}
		obj := listing.entries[stdpath.Base(name)]
		if obj == nil {
			return nil, errs.ObjectNotFound
		}
		return obj, nil
	}
}

func freshBatchDirectory(ctx context.Context, storage driver.Driver, parent string) (map[string]model.Obj, error) {
	files, err := List(ctx, storage, parent, model.ListArgs{Refresh: true, SkipHook: true})
	if err != nil {
		return nil, err
	}
	entries := make(map[string]model.Obj, len(files))
	ids := make(map[string]bool, len(files))
	for _, obj := range files {
		name, id := obj.GetName(), obj.GetID()
		if name == "" || id == "" || entries[name] != nil || ids[id] || model.ObjHasMask(obj, model.Temp) {
			return nil, errors.New("invalid or ambiguous 115 Open directory listing")
		}
		entries[name], ids[id] = obj, true
	}
	for _, virtual := range GetStorageVirtualFilesByPath(Key(storage, parent)) {
		entries[virtual.GetName()] = virtual
	}
	return entries, nil
}

func batchValidationFailure(paths []string, results []error) []error {
	var cause error
	for _, err := range results {
		if err != nil {
			cause = err
			break
		}
	}
	for index, name := range paths {
		if name == "" {
			continue
		}
		if results[index] == nil {
			results[index] = cause
		}
		results[index] = &errs.BatchNotSent{Err: results[index]}
	}
	return results
}

func MoveBatch(ctx context.Context, storage driver.Driver, srcPaths []string, dstDirPath string, skipHooks []bool) []error {
	results := make([]error, len(srcPaths))
	moveIndividually := func() []error {
		individualResults := make([]error, len(srcPaths))
		for index, srcPath := range srcPaths {
			if srcPath == "" {
				continue
			}
			moveCtx := ctx
			if index < len(skipHooks) && skipHooks[index] {
				moveCtx = context.WithValue(ctx, conf.SkipHookKey, struct{}{})
			}
			individualResults[index] = Move(moveCtx, storage, srcPath, dstDirPath)
			if individualResults[index] != nil {
				individualResults[index] = &errs.BatchStopped{Err: individualResults[index]}
				break
			}
		}
		return individualResults
	}
	batchMover, ok := storage.(driver.BatchMove)
	if !ok {
		return moveIndividually()
	}
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return moveIndividually()
	}
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	type preparedMove struct {
		index            int
		srcDirPath       string
		srcRawObj        model.Obj
		srcObj           model.Obj
		shouldHandleHook bool
	}
	preparedMoves := make([]preparedMove, 0, len(srcPaths))
	moveByID := make(map[string]int, len(srcPaths))
	duplicateIndices := make(map[int][]int, len(srcPaths))
	hasValidationError := false
	var dstDir model.Obj
	var dstDirErr error
	dstDirResolved := false
	lookup := batchSourceLookup(ctx, storage)
	for index, originalPath := range srcPaths {
		if originalPath == "" {
			continue
		}
		srcPath := utils.FixAndCleanPath(originalPath)
		if utils.PathEqual(srcPath, "/") {
			results[index] = errors.New("move root folder is not allowed")
			hasValidationError = true
			continue
		}
		srcDirPath := stdpath.Dir(srcPath)
		if dstDirPath == srcDirPath {
			results[index] = errors.New("move in place")
			hasValidationError = true
			continue
		}
		srcRawObj, err := lookup(srcPath)
		if err != nil {
			results[index] = errors.WithMessage(err, "failed to get src object")
			hasValidationError = true
			continue
		}
		if model.ObjHasMask(srcRawObj, model.NoMove) {
			results[index] = errors.WithStack(errs.PermissionDenied)
			hasValidationError = true
			continue
		}
		if !dstDirResolved {
			dstDir, dstDirErr = moveDirectory(ctx, storage, dstDirPath)
			dstDirResolved = true
		}
		if dstDirErr != nil {
			results[index] = errors.WithMessage(dstDirErr, "failed to get dst dir")
			hasValidationError = true
			continue
		}
		if !dstDir.IsDir() || model.ObjHasMask(dstDir, model.NoWrite) {
			results[index] = errors.WithStack(errs.PermissionDenied)
			hasValidationError = true
			continue
		}
		srcObj := model.UnwrapObjName(srcRawObj)
		if srcObj.GetID() != "" {
			if uniqueIndex, exists := moveByID[srcObj.GetID()]; exists {
				preparedMoves[uniqueIndex].shouldHandleHook = preparedMoves[uniqueIndex].shouldHandleHook || index >= len(skipHooks) || !skipHooks[index]
				duplicateIndices[uniqueIndex] = append(duplicateIndices[uniqueIndex], index)
				continue
			}
			moveByID[srcObj.GetID()] = len(preparedMoves)
		}
		preparedMoves = append(preparedMoves, preparedMove{
			index:            index,
			srcDirPath:       srcDirPath,
			srcRawObj:        srcRawObj,
			srcObj:           srcObj,
			shouldHandleHook: index >= len(skipHooks) || !skipHooks[index],
		})
	}
	if hasValidationError && storage.Config().Name == "115 Open" {
		return batchValidationFailure(srcPaths, results)
	}
	if len(preparedMoves) == 0 {
		return results
	}
	if hasValidationError {
		return moveIndividually()
	}
	srcObjs := make([]model.Obj, len(preparedMoves))
	for index, preparedMove := range preparedMoves {
		srcObjs[index] = preparedMove.srcObj
	}
	moveErrors, err := batchMover.MoveBatch(ctx, srcObjs, dstDir)
	if err != nil {
		for uniqueIndex, preparedMove := range preparedMoves {
			results[preparedMove.index] = errors.WithStack(err)
			for _, duplicateIndex := range duplicateIndices[uniqueIndex] {
				results[duplicateIndex] = errors.WithStack(err)
			}
		}
		return results
	}
	if len(moveErrors) != len(preparedMoves) {
		err = errors.Errorf("batch move returned %d results for %d objects", len(moveErrors), len(preparedMoves))
		for uniqueIndex, preparedMove := range preparedMoves {
			results[preparedMove.index] = errors.WithStack(err)
			for _, duplicateIndex := range duplicateIndices[uniqueIndex] {
				results[duplicateIndex] = errors.WithStack(err)
			}
		}
		return results
	}
	for uniqueIndex, preparedMove := range preparedMoves {
		itemErr := errors.WithStack(moveErrors[uniqueIndex])
		results[preparedMove.index] = itemErr
		for _, duplicateIndex := range duplicateIndices[uniqueIndex] {
			results[duplicateIndex] = itemErr
		}
		if itemErr != nil {
			continue
		}
		moveCtx := ctx
		if !preparedMove.shouldHandleHook {
			moveCtx = context.WithValue(ctx, conf.SkipHookKey, struct{}{})
		}
		recordMoveSuccess(moveCtx, storage, preparedMove.srcDirPath, dstDirPath, preparedMove.srcRawObj, preparedMove.srcObj, nil)
	}
	return results
}

func Rename(ctx context.Context, storage driver.Driver, srcPath, dstName string) error {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	srcPath = utils.FixAndCleanPath(srcPath)
	if utils.PathEqual(srcPath, "/") {
		return errors.New("rename root folder is not allowed")
	}
	srcRawObj, err := Get(ctx, storage, srcPath, true)
	if err != nil {
		return errors.WithMessage(err, "failed to get src object")
	}
	if model.ObjHasMask(srcRawObj, model.NoRename) {
		return errors.WithStack(errs.PermissionDenied)
	}
	oldName := srcRawObj.GetName()
	srcObj := model.UnwrapObjName(srcRawObj)

	var newObj model.Obj
	switch s := storage.(type) {
	case driver.RenameResult:
		newObj, err = s.Rename(ctx, srcObj, dstName)
	case driver.Rename:
		err = s.Rename(ctx, srcObj, dstName)
	default:
		return errs.NotImplement
	}
	if err != nil {
		return errors.WithStack(err)
	}

	dirKey := Key(storage, stdpath.Dir(srcPath))
	if srcRawObj.IsDir() {
		Cache.deleteDirectoryTree(stdpath.Join(dirKey, oldName))
	} else {
		Cache.linkCache.DeleteKey(stdpath.Join(dirKey, oldName))
		Cache.linkCache.DeleteKey(stdpath.Join(dirKey, dstName))
	}
	if !storage.Config().NoCache {
		if cache, exist := Cache.dirCache.Get(dirKey); exist {
			if newObj == nil {
				newObj = &model.ObjWrapMask{Obj: &model.ObjWrapName{Name: dstName, Obj: srcObj}, Mask: model.Temp}
			}
			newObj = wrapObjName(storage, newObj)
			cache.UpdateObject(oldName, newObj)
		}
	}

	if ctx.Value(conf.SkipHookKey) != nil || !needHandleObjsUpdateHook() {
		return nil
	}
	dstDirPath := stdpath.Dir(srcPath)
	if !srcObj.IsDir() {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
	} else {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, stdpath.Join(dstDirPath, srcObj.GetName()), true)
	}
	return nil
}

// Copy Just copy file[s] in a storage
func Copy(ctx context.Context, storage driver.Driver, srcPath, dstDirPath string) error {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	srcPath = utils.FixAndCleanPath(srcPath)
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	if dstDirPath == stdpath.Dir(srcPath) {
		return errors.WithStack(errs.NotImplement)
	}
	srcRawObj, err := Get(ctx, storage, srcPath, true)
	if err != nil {
		return errors.WithMessage(err, "failed to get src object")
	}
	// if model.ObjHasMask(srcRawObj, model.NoCopy) {
	// 	return errors.WithStack(errs.PermissionDenied)
	// }
	srcObj := model.UnwrapObjName(srcRawObj)
	dstDir, err := GetUnwrap(ctx, storage, dstDirPath)
	if err != nil {
		return errors.WithMessage(err, "failed to get dst dir")
	}
	if model.ObjHasMask(dstDir, model.NoWrite) {
		return errors.WithStack(errs.PermissionDenied)
	}

	var newObj model.Obj
	switch s := storage.(type) {
	case driver.CopyResult:
		newObj, err = s.Copy(ctx, srcObj, dstDir)
	case driver.Copy:
		err = s.Copy(ctx, srcObj, dstDir)
	default:
		err = errs.NotImplement
	}
	if err != nil {
		return errors.WithStack(err)
	}

	dstKey := Key(storage, dstDirPath)
	if !srcRawObj.IsDir() {
		Cache.linkCache.DeleteKey(stdpath.Join(dstKey, srcRawObj.GetName()))
	}
	if !storage.Config().NoCache {
		if cache, exist := Cache.dirCache.Get(dstKey); exist {
			if newObj == nil {
				newObj = &model.ObjWrapMask{Obj: srcRawObj, Mask: model.Temp}
			} else {
				newObj = wrapObjName(storage, newObj)
			}
			cache.UpdateObject(srcRawObj.GetName(), newObj)
		}
	}

	if ctx.Value(conf.SkipHookKey) != nil || !needHandleObjsUpdateHook() {
		return nil
	}
	if !srcObj.IsDir() {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
	} else {
		go objsUpdateHook(context.WithoutCancel(ctx), storage, stdpath.Join(dstDirPath, srcObj.GetName()), true)
	}
	return nil
}

func Remove(ctx context.Context, storage driver.Driver, path string) error {
	return RemoveIfSameID(ctx, storage, path, "")
}

func RemoveIfSameID(ctx context.Context, storage driver.Driver, path, expectedID string) error {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	path = utils.FixAndCleanPath(path)
	if utils.PathEqual(path, "/") {
		return errors.New("delete root folder is not allowed")
	}
	rawObj, err := Get(ctx, storage, path, true)
	if err != nil {
		// if object not found, it's ok
		if errs.IsObjectNotFound(err) {
			log.Debugf("%s have been removed", path)
			return nil
		}
		return errors.WithMessage(err, "failed to get object")
	}
	if expectedID != "" && (rawObj.GetID() != expectedID || rawObj.IsDir()) {
		return errors.New("source object changed before removal")
	}
	if model.ObjHasMask(rawObj, model.NoRemove) {
		return errors.WithStack(errs.PermissionDenied)
	}
	dirPath := stdpath.Dir(path)

	switch s := storage.(type) {
	case driver.Remove:
		err = s.Remove(ctx, model.UnwrapObjName(rawObj))
		if err == nil {
			Cache.removeDirectoryObject(storage, dirPath, rawObj)
		}
	default:
		return errs.NotImplement
	}
	return errors.WithStack(err)
}

func RemoveBatch(ctx context.Context, storage driver.Driver, paths []string) []error {
	results := make([]error, len(paths))
	removeIndividually := func() []error {
		individualResults := make([]error, len(paths))
		for index, path := range paths {
			if path == "" {
				continue
			}
			individualResults[index] = Remove(ctx, storage, path)
			if individualResults[index] != nil {
				individualResults[index] = &errs.BatchStopped{Err: individualResults[index]}
				break
			}
		}
		return individualResults
	}
	batchRemover, ok := storage.(driver.BatchRemove)
	if !ok {
		return removeIndividually()
	}
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return removeIndividually()
	}
	type preparedRemove struct {
		index  int
		dir    string
		object model.Obj
	}
	preparedRemoves := make([]preparedRemove, 0, len(paths))
	hasValidationError := false
	lookup := batchSourceLookup(ctx, storage)
	var absent []int
	for index, originalPath := range paths {
		if originalPath == "" {
			continue
		}
		path := utils.FixAndCleanPath(originalPath)
		if utils.PathEqual(path, "/") {
			results[index] = errors.New("delete root folder is not allowed")
			hasValidationError = true
			continue
		}
		rawObj, err := lookup(path)
		if err != nil {
			if !errs.IsObjectNotFound(err) {
				results[index] = errors.WithMessage(err, "failed to get object")
				hasValidationError = true
			} else {
				absent = append(absent, index)
			}
			continue
		}
		if model.ObjHasMask(rawObj, model.NoRemove) {
			results[index] = errors.WithStack(errs.PermissionDenied)
			hasValidationError = true
			continue
		}
		object := model.UnwrapObjName(rawObj)
		preparedRemoves = append(preparedRemoves, preparedRemove{
			index:  index,
			dir:    stdpath.Dir(path),
			object: object,
		})
	}
	if hasValidationError && storage.Config().Name == "115 Open" {
		return batchValidationFailure(paths, results)
	}
	if len(preparedRemoves) == 0 {
		return results
	}
	if hasValidationError {
		return removeIndividually()
	}
	objects := make([]model.Obj, len(preparedRemoves))
	for index, preparedRemove := range preparedRemoves {
		objects[index] = preparedRemove.object
	}
	removeErrors, err := batchRemover.RemoveBatch(ctx, objects)
	if err != nil || len(removeErrors) != len(objects) || slices.ContainsFunc(removeErrors, func(err error) bool { return err != nil }) {
		for _, index := range absent {
			results[index] = &errs.BatchNotSent{Err: errs.ObjectNotFound}
		}
	}
	if err != nil {
		for _, preparedRemove := range preparedRemoves {
			results[preparedRemove.index] = errors.WithStack(err)
		}
		return results
	}
	if len(removeErrors) != len(preparedRemoves) {
		err = errors.Errorf("batch remove returned %d results for %d objects", len(removeErrors), len(preparedRemoves))
		for _, preparedRemove := range preparedRemoves {
			results[preparedRemove.index] = errors.WithStack(err)
		}
		return results
	}
	for index, preparedRemove := range preparedRemoves {
		results[preparedRemove.index] = errors.WithStack(removeErrors[index])
		if removeErrors[index] == nil {
			Cache.removeDirectoryObject(storage, preparedRemove.dir, preparedRemove.object)
		}
	}
	return results
}

func Put(ctx context.Context, storage driver.Driver, dstDirPath string, file model.FileStreamer, up driver.UpdateProgress) error {
	defer func() {
		if err := file.Close(); err != nil {
			log.Errorf("failed to close file streamer, %v", err)
		}
	}()
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	// UrlTree PUT
	if storage.Config().OnlyIndices {
		var link string
		dstDirPath, link = urlTreeSplitLineFormPath(stdpath.Join(dstDirPath, file.GetName()))
		file = &stream.FileStream{Obj: &model.Object{Name: link}, Closers: utils.Closers{file}}
	}
	// if file exist and size = 0, delete it
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	dstPath := stdpath.Join(dstDirPath, file.GetName())
	tempName := file.GetName() + ".openlist_to_delete"
	tempPath := stdpath.Join(dstDirPath, tempName)
	fi, err := GetUnwrap(ctx, storage, dstPath)
	if err == nil {
		if fi.GetSize() == 0 {
			err = Remove(ctx, storage, dstPath)
			if err != nil {
				return errors.WithMessagef(err, "while uploading, failed remove existing file which size = 0")
			}
		} else if storage.Config().NoOverwriteUpload && ctx.Value(conf.SkipNoOverwriteKey) == nil {
			// try to rename old obj
			err = Rename(ctx, storage, dstPath, tempName)
			if err != nil {
				return err
			}
		} else {
			file.SetExist(fi)
		}
	}
	err = MakeDir(ctx, storage, dstDirPath)
	if err != nil && !errs.IsObjectAlreadyExists(err) {
		return errors.WithMessagef(err, "failed to make dir [%s]", dstDirPath)
	}
	parentDir, err := GetUnwrap(ctx, storage, dstDirPath)
	// this should not happen
	if err != nil {
		return errors.WithMessagef(err, "failed to get dir [%s]", dstDirPath)
	}
	if model.ObjHasMask(parentDir, model.NoWrite) {
		return errors.WithStack(errs.PermissionDenied)
	}
	// if up is nil, set a default to prevent panic
	if up == nil {
		up = func(p float64) {}
	}

	// 如果小于0，则通过缓存获取完整大小，可能发生于流式上传
	if file.GetSize() < 0 {
		log.Warnf("file size < 0, try to get full size from cache")
		file.CacheFullAndWriter(nil, nil)
	}

	var newObj model.Obj
	switch s := storage.(type) {
	case driver.PutResult:
		newObj, err = s.Put(ctx, parentDir, file, up)
	case driver.Put:
		err = s.Put(ctx, parentDir, file, up)
	default:
		return errs.NotImplement
	}
	if err == nil {
		Cache.linkCache.DeleteKey(Key(storage, dstPath))
		if !storage.Config().NoCache {
			if cache, exist := Cache.dirCache.Get(Key(storage, dstDirPath)); exist {
				if newObj == nil {
					newObj = &model.Object{
						Name:     file.GetName(),
						Size:     file.GetSize(),
						Modified: file.ModTime(),
						Ctime:    file.CreateTime(),
						Mask:     model.Temp,
					}
				}
				newObj = wrapObjName(storage, newObj)
				cache.UpdateObject(newObj.GetName(), newObj)
			}
		}

		if ctx.Value(conf.SkipHookKey) == nil && needHandleObjsUpdateHook() {
			go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
		}
	}
	log.Debugf("put file [%s] done", file.GetName())
	if storage.Config().NoOverwriteUpload && fi != nil && fi.GetSize() > 0 {
		if err != nil {
			// upload failed, recover old obj
			err := Rename(ctx, storage, tempPath, file.GetName())
			if err != nil {
				log.Errorf("failed recover old obj: %+v", err)
			}
		} else {
			// upload success, remove old obj
			err = Remove(ctx, storage, tempPath)
		}
	}
	return errors.WithStack(err)
}

func PutURL(ctx context.Context, storage driver.Driver, dstDirPath, dstName, url string) error {
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	dstPath := stdpath.Join(dstDirPath, dstName)

	if _, err := Get(ctx, storage, dstPath); err == nil {
		return errors.WithStack(errs.ObjectAlreadyExists)
	}
	err := MakeDir(ctx, storage, dstDirPath)
	if err != nil {
		return errors.WithMessagef(err, "failed to make dir [%s]", dstDirPath)
	}
	dstDir, err := GetUnwrap(ctx, storage, dstDirPath)
	if err != nil {
		return errors.WithMessagef(err, "failed to get dir [%s]", dstDirPath)
	}
	if model.ObjHasMask(dstDir, model.NoWrite) {
		return errors.WithStack(errs.PermissionDenied)
	}
	var newObj model.Obj
	switch s := storage.(type) {
	case driver.PutURLResult:
		newObj, err = s.PutURL(ctx, dstDir, dstName, url)
	case driver.PutURL:
		err = s.PutURL(ctx, dstDir, dstName, url)
	default:
		return errors.WithStack(errs.NotImplement)
	}
	if err == nil {
		Cache.linkCache.DeleteKey(Key(storage, dstPath))
		if !storage.Config().NoCache {
			if cache, exist := Cache.dirCache.Get(Key(storage, dstDirPath)); exist {
				if newObj == nil {
					t := time.Now()
					newObj = &model.Object{
						Name:     dstName,
						Modified: t,
						Ctime:    t,
						Mask:     model.Temp,
					}
				}
				newObj = wrapObjName(storage, newObj)
				cache.UpdateObject(newObj.GetName(), newObj)
			}

			if ctx.Value(conf.SkipHookKey) == nil && needHandleObjsUpdateHook() {
				go objsUpdateHook(context.WithoutCancel(ctx), storage, dstDirPath, false)
			}
		}
	}
	log.Debugf("put url [%s](%s) done", dstName, url)
	return errors.WithStack(err)
}

func GetDirectUploadTools(storage driver.Driver) []string {
	du, ok := storage.(driver.DirectUploader)
	if !ok {
		return nil
	}
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return nil
	}
	return du.GetDirectUploadTools()
}

func GetDirectUploadInfo(ctx context.Context, tool string, storage driver.Driver, dstDirPath, dstName string, fileSize int64, overwrite bool) (any, error) {
	du, ok := storage.(driver.DirectUploader)
	if !ok {
		return nil, errors.WithStack(errs.NotImplement)
	}
	if storage.Config().CheckStatus && storage.GetStorage().Status != WORK {
		return nil, errors.WithMessagef(errs.StorageNotInit, "storage status: %s", storage.GetStorage().Status)
	}
	dstDirPath = utils.FixAndCleanPath(dstDirPath)
	dstPath := stdpath.Join(dstDirPath, dstName)
	var err error
	if !overwrite {
		_, err = Get(ctx, storage, dstPath)
		if err == nil {
			return nil, errors.WithStack(errs.ObjectAlreadyExists)
		}
		if !errs.IsObjectNotFound(err) {
			return nil, errors.WithMessage(err, "failed to check if object exists")
		}
	}
	err = MakeDir(ctx, storage, dstDirPath)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to make dir [%s]", dstDirPath)
	}
	dstDir, err := GetUnwrap(ctx, storage, dstDirPath)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to get dir [%s]", dstDirPath)
	}
	info, err := du.GetDirectUploadInfo(ctx, tool, dstDir, dstName, fileSize)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return info, nil
}

func objsUpdateHook(ctx context.Context, storage driver.Driver, dirPath string, recursive bool) {
	files, err := List(ctx, storage, dirPath, model.ListArgs{SkipHook: true})
	if err != nil {
		return
	}
	if !recursive {
		HandleObjsUpdateHook(ctx, utils.GetFullPath(storage.GetStorage().MountPath, dirPath), files)
		return
	}
	var limiter *rate.Limiter
	if l, _ := GetSettingItemByKey(conf.HandleHookRateLimit); l != nil {
		if f, e := strconv.ParseFloat(l.Value, 64); e == nil && f > .0 {
			limiter = rate.NewLimiter(rate.Limit(f), 1)
		}
	}
	recursivelyObjsUpdateHook(ctx, storage, dirPath, files, limiter)
}
func recursivelyObjsUpdateHook(ctx context.Context, storage driver.Driver, dirPath string, files []model.Obj, limiter *rate.Limiter) {
	HandleObjsUpdateHook(ctx, utils.GetFullPath(storage.GetStorage().MountPath, dirPath), files)
	for _, f := range files {
		if utils.IsCanceled(ctx) {
			return
		}
		if !f.IsDir() {
			continue
		}
		dstPath := stdpath.Join(dirPath, f.GetName())
		if limiter != nil {
			if err := limiter.Wait(ctx); err != nil {
				return
			}
		}
		files, err := List(ctx, storage, dstPath, model.ListArgs{SkipHook: true})
		if err == nil {
			recursivelyObjsUpdateHook(ctx, storage, dstPath, files, limiter)
		}
	}
}

func needHandleObjsUpdateHook() bool {
	if len(objsUpdateHooks) < 1 {
		return false
	}
	needHandle, _ := GetSettingItemByKey(conf.HandleHookAfterWriting)
	return needHandle != nil && (needHandle.Value == "true" || needHandle.Value == "1")
}

func wrapObjsName(storage driver.Driver, objs []model.Obj) {
	if _, ok := storage.(driver.Getter); !ok {
		model.WrapObjsName(objs)
	}
}
func wrapObjName(storage driver.Driver, obj model.Obj) model.Obj {
	if _, ok := storage.(driver.Getter); !ok {
		return model.WrapObjName(obj)
	}
	return obj
}
