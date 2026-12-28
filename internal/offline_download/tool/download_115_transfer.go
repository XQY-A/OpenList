package tool

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/task"
	"github.com/OpenListTeam/OpenList/v4/internal/task_group"
)

type transferManifest map[string]map[string]string

type transfer115Source interface {
	driver.Driver
	driver.Getter
	WithOfflineAccount(context.Context, string, func() error) error
}

type transfer115Binding struct {
	StorageID uint   `json:"storage_id"`
	AccountID string `json:"account_id"`
	FileID    string `json:"file_id"`
}

var err115NotVisible = errors.New("115 Open completed download is not fully visible")

func (batch *open115Batch) enqueueTransfers(pending []*DownloadTask) error {
	member := pending[0]
	storage, root, err := op.GetStorageAndActualPath(member.TempDir)
	if err != nil {
		return err
	}
	source, ok := storage.(transfer115Source)
	ref := member.Open115Reference()
	if !ok || storage.GetStorage().ID != ref.StorageID || ref.AccountID == "" {
		return errors.New("115 Open temporary path no longer belongs to the original storage")
	}
	destination, target, err := op.GetStorageAndActualPath(member.DstDirPath)
	if err != nil {
		return err
	}
	if TransferTaskManager == nil {
		return errors.New("offline transfer manager is not initialized")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	ctx = context.WithValue(ctx, conf.UserKey, member.Creator)
	ctx = context.WithValue(ctx, conf.ApiUrlKey, member.ApiUrl)
	var files transferManifest
	for attempt := 0; ; attempt++ {
		err = source.WithOfflineAccount(ctx, ref.AccountID, func() error {
			var listErr error
			files, listErr = batch.collectTransfers(ctx, source, root, pending)
			return listErr
		})
		if !errors.Is(err, err115NotVisible) || attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if err != nil {
		return err
	}
	if err := batch.setTransferState("transferring"); err != nil {
		return err
	}
	for taskID, paths := range files {
		for relative, id := range paths {
			item := &TransferTask{
				TaskData: fs.TaskData{
					TaskExtension: task.TaskExtension{Creator: member.Creator, ApiUrl: member.ApiUrl},
					SrcActualPath: path.Join(root, relative), DstActualPath: path.Join(target, path.Dir(relative)),
					SrcStorage: source, DstStorage: destination,
					SrcStorageMp: source.GetStorage().MountPath, DstStorageMp: destination.GetStorage().MountPath,
				},
				DeletePolicy: member.DeletePolicy,
				Source115:    &transfer115Binding{StorageID: ref.StorageID, AccountID: ref.AccountID, FileID: id},
			}
			item.groupID = path.Join(item.DstStorageMp, item.DstActualPath)
			task_group.TransferCoordinator.AddTask(item.groupID, nil)
			TransferTaskManager.Add(item)
		}
		batch.manifest[taskID] = paths
	}
	return batch.setTransferState("completed")
}

func (batch *open115Batch) collectTransfers(ctx context.Context, source driver.Driver, root string, pending []*DownloadTask) (transferManifest, error) {
	entries, err := op.List(ctx, source, root, model.ListArgs{Refresh: true, SkipHook: true})
	if err != nil {
		return nil, err
	}
	byName := make(map[string]model.Obj)
	byID := make(map[string]model.Obj)
	for _, entry := range entries {
		if entry.GetID() == "" || byName[entry.GetName()] != nil || byID[entry.GetID()] != nil {
			return nil, errors.New("ambiguous 115 Open source directory")
		}
		byName[entry.GetName()] = entry
		byID[entry.GetID()] = entry
	}
	seen := make(map[string]bool)
	claimed := make(map[string]bool)
	for _, paths := range batch.manifest {
		for relative, id := range paths {
			seen[id], claimed[relative] = true, true
		}
	}
	selected := make(transferManifest)
	names := make(map[string]int)
	owners := make(map[string]string)
	for _, sibling := range batch.tasks {
		sibling.mu.RLock()
		name, id := sibling.cloudName, sibling.cloudFileID
		sibling.mu.RUnlock()
		names[name]++
		if id != "" {
			if owners[id] != "" {
				return nil, errors.New("115 Open source file is claimed by multiple tasks")
			}
			owners[id] = sibling.GetID()
		}
	}
	for _, member := range pending {
		member.mu.RLock()
		name, id, size := member.cloudName, member.cloudFileID, member.TotalBytes
		member.mu.RUnlock()
		entry := byName[name]
		if id != "" {
			entry = byID[id]
		} else if name == "" || names[name] != 1 {
			return nil, errors.New("ambiguous 115 Open download name without a file ID")
		}
		if entry == nil {
			return nil, fmt.Errorf("%w for task %s", err115NotVisible, member.GetID())
		}
		paths := make(map[string]string)
		visible, err := collect115Files(ctx, source, root, "", entry, paths, seen, claimed)
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 || (size > 0 && visible != size) {
			return nil, fmt.Errorf("%w for task %s", err115NotVisible, member.GetID())
		}
		for _, fileID := range paths {
			if owner := owners[fileID]; owner != "" && owner != member.GetID() {
				return nil, errors.New("115 Open source file belongs to another task")
			}
		}
		selected[member.GetID()] = paths
	}
	return selected, nil
}

func collect115Files(ctx context.Context, source driver.Driver, root, parent string, entry model.Obj, paths map[string]string, seen, claimed map[string]bool) (int64, error) {
	name, id := entry.GetName(), entry.GetID()
	relative := path.Join(parent, name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || id == "" || seen[id] || claimed[relative] {
		return 0, errors.New("invalid or duplicate 115 Open transfer source")
	}
	seen[id], claimed[relative] = true, true
	if !entry.IsDir() {
		paths[relative] = id
		return entry.GetSize(), nil
	}
	entries, err := op.List(ctx, source, path.Join(root, relative), model.ListArgs{Refresh: true, SkipHook: true})
	if err != nil {
		return 0, err
	}
	var total int64
	for _, child := range entries {
		size, err := collect115Files(ctx, source, root, relative, child, paths, seen, claimed)
		if err != nil {
			return 0, err
		}
		total += size
	}
	return total, nil
}

func (item *TransferTask) with115Source(run func(transfer115Source) error) error {
	source, ok := item.SrcStorage.(transfer115Source)
	binding := item.Source115
	if !ok || source.GetStorage().ID != binding.StorageID {
		return errors.New("115 Open transfer source storage changed")
	}
	return source.WithOfflineAccount(item.Ctx(), binding.AccountID, func() error {
		return run(source)
	})
}
