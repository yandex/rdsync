package app

import (
	"errors"
	"fmt"

	"github.com/yandex/rdsync/internal/dcs"
)

func (app *App) hasData(state *HostState) bool {
	return state != nil && state.KeysCount > app.config.Valkey.MinKeys
}

func (app *App) lacksData(state *HostState) bool {
	return app.masterInfo != nil && app.masterInfo.HasKeys && !app.hasData(state)
}

func (app *App) getMasterInfo() (*MasterInfo, error) {
	var masterInfo MasterInfo
	err := app.dcs.Get(pathMasterInfo, &masterInfo)
	if err != nil {
		if errors.Is(err, dcs.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("get master info from dcs: %w", err)
	}
	return &masterInfo, nil
}

func (app *App) loadMasterInfo() error {
	if app.masterInfo != nil {
		return nil
	}
	masterInfo, err := app.getMasterInfo()
	if err != nil {
		return err
	}
	if masterInfo == nil {
		masterInfo = &MasterInfo{}
	}
	app.masterInfo = masterInfo
	return nil
}

func (app *App) setMasterInfo(masterInfo MasterInfo) error {
	err := app.dcs.Set(pathMasterInfo, masterInfo)
	if err != nil {
		return fmt.Errorf("set master info in dcs: %w", err)
	}
	app.masterInfo = &masterInfo
	return nil
}

func masterInfoNeedsWrite(current, observed MasterInfo) bool {
	if current == observed {
		return false
	}
	if current.RunID != observed.RunID && current.HasKeys && !observed.HasKeys {
		return false
	}
	return true
}

func isMasterInfoObservable(state *HostState) bool {
	return state != nil && state.PingOk && state.Error == "" && state.IsMaster && !state.IsOffline
}

func (app *App) updateMasterInfo(shardState map[string]*HostState, master string) error {
	if app.masterInfo == nil {
		return fmt.Errorf("master info is not loaded")
	}
	masterState := shardState[master]
	if !isMasterInfoObservable(masterState) {
		return nil
	}
	observed := MasterInfo{RunID: masterState.RunID, HasKeys: app.hasData(masterState)}
	if !masterInfoNeedsWrite(*app.masterInfo, observed) {
		if *app.masterInfo != observed {
			if app.shardHasData(shardState) {
				app.logger.Error().Msgf("Master was restarted and lost its data: %v -> %v. Keeping master info.", app.masterInfo, &observed)
			} else {
				app.logger.Error().Msgf(
					"Master was restarted and lost its data, but no host in the shard has data: %v -> %v. Accepting observed master info.",
					app.masterInfo, &observed,
				)
				return app.setMasterInfo(observed)
			}
		}
		return nil
	}
	app.logger.Info().Msgf("Updating master info: %v -> %v", app.masterInfo, &observed)
	return app.setMasterInfo(observed)
}

func (app *App) shardHasData(shardState map[string]*HostState) bool {
	for _, state := range shardState {
		if state == nil || state.Error != "" || !state.PingOk {
			return true
		}
		if app.hasData(state) {
			return true
		}
	}
	return false
}
