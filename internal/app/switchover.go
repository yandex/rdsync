package app

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/yandex/rdsync/internal/dcs"
	"github.com/yandex/rdsync/internal/valkey"
)

const (
	switchoverVersion = 1
)

func (app *App) countAliveHAReplicasWithinNodes(nodes []string, shardState map[string]*HostState) int {
	cnt := 0
	for _, hostname := range nodes {
		state, ok := shardState[hostname]
		if ok && state.PingOk && state.PingStable && state.ReplicaState != nil && !app.lacksData(state) {
			cnt++
		}
	}
	return cnt
}

func (app *App) getLastSwitchover() Switchover {
	var lastSwitch, lastRejectedSwitch Switchover
	err := app.dcs.Get(pathLastSwitch, &lastSwitch)
	if err != nil && !errors.Is(err, dcs.ErrNotFound) {
		app.logger.Error().Err(err).Msg(pathLastSwitch)
	}
	errRejected := app.dcs.Get(pathLastRejectedSwitch, &lastRejectedSwitch)
	if errRejected != nil && !errors.Is(errRejected, dcs.ErrNotFound) {
		app.logger.Error().Err(errRejected).Msg(pathLastRejectedSwitch)
	}

	if lastRejectedSwitch.InitiatedAt.After(lastSwitch.InitiatedAt) {
		return lastRejectedSwitch
	}

	return lastSwitch
}

func (app *App) approveSwitchover(switchover *Switchover, activeNodes []string, shardState map[string]*HostState) error {
	if switchover.RunCount > 0 {
		return nil
	}
	permissibleReplicas := app.countAliveHAReplicasWithinNodes(activeNodes, shardState)
	failoverQuorum := app.getFailoverQuorum(activeNodes)
	if permissibleReplicas < failoverQuorum {
		return fmt.Errorf("no quorum, have %d replicas while %d is required", permissibleReplicas, failoverQuorum)
	}
	return nil
}

func (app *App) startSwitchover(switchover *Switchover) error {
	app.logger.Info().Msgf("Switchover: %s => %s starting", switchover.From, switchover.To)
	switchover.StartedAt = time.Now()
	switchover.StartedBy = app.config.Hostname
	return app.dcs.Update(pathCurrentSwitch, switchover)
}

func (app *App) failSwitchover(switchover *Switchover, err error) error {
	app.logger.Error().Err(err).Msgf("Switchover: %s => %s failed", switchover.From, switchover.To)
	switchover.RunCount++
	switchover.Progress = nil
	switchover.Result = new(SwitchoverResult)
	switchover.Result.Ok = false
	switchover.Result.Error = err.Error()
	switchover.Result.FinishedAt = time.Now()

	return app.dcs.Update(pathCurrentSwitch, switchover)
}

func (app *App) updateSwitchover(switchover *Switchover) error {
	if switchover.Progress == nil {
		return fmt.Errorf("update switchover without progress is not possible")
	}

	return app.dcs.Update(pathCurrentSwitch, switchover)
}

func (app *App) finishSwitchover(switchover *Switchover, switchErr error) error {
	result := true
	action := "finished"
	path := pathLastSwitch
	if switchErr != nil {
		result = false
		action = "rejected"
		path = pathLastRejectedSwitch
	}

	app.logger.Info().Msgf("Switchover: %s => %s %s", switchover.From, switchover.To, action)
	switchover.Progress = nil
	switchover.Result = new(SwitchoverResult)
	switchover.Result.Ok = result
	switchover.Result.FinishedAt = time.Now()

	var eventName string

	if switchErr != nil {
		eventName = "switchover_failed"
		if switchover.Cause == CauseAuto {
			eventName = "failover_failed"
		}
		switchover.Result.Error = switchErr.Error()
	} else {
		// Report success timing
		eventName = "switchover_complete"
		if switchover.Cause == CauseAuto {
			eventName = "failover_complete"
		}
	}
	dur := time.Since(switchover.StartedAt)
	app.timings.reportTiming(eventName, dur)

	err := app.dcs.Delete(pathCurrentSwitch)
	if err != nil {
		return err
	}
	return app.dcs.Set(path, switchover)
}

func filterOut(a, b []string) (res []string) {
	for _, i := range a {
		if !slices.Contains(b, i) {
			res = append(res, i)
		}
	}
	return
}

func (app *App) checkSwitchoverOffsets(states map[string]*HostState, host string, resuming bool) error {
	offset := getOffset(states[host])
	for other, state := range states {
		otherOffset := getOffset(state)
		if state == nil || otherOffset <= offset {
			continue
		}
		if state.HasUserKeys == nil {
			return fmt.Errorf("%s has unknown keyspace and offset %d, ahead of %s at %d", other, otherOffset, host, offset)
		}
		if resuming && !app.lacksData(state) {
			return fmt.Errorf("%s at offset %d is ahead of saved switchover node %s at %d", other, otherOffset, host, offset)
		}
	}
	return nil
}

func (app *App) selectNewMaster(switchover *Switchover, states, shardState map[string]*HostState, activeNodes []string) (string, string, error) {
	candidates := make(map[string]*HostState, len(states))
	for host, state := range states {
		if app.lacksData(state) {
			app.logger.Warn().Msgf("Switchover: skipping %s as candidate: user data check failed", host)
			continue
		}
		candidates[host] = state
	}
	mostRecent := app.findMostRecentNode(candidates)
	if mostRecent == "" {
		return "", "", fmt.Errorf("no candidates with data for new master")
	}
	if err := app.checkSwitchoverOffsets(states, mostRecent, false); err != nil {
		return "", "", err
	}
	var newMaster string
	if switchover.To != "" {
		newMaster = switchover.To
	} else if switchover.From != "" {
		var err error
		newMaster, err = app.getMostDesirableNode(candidates, switchover.From)
		if err != nil {
			errsResume := runParallel(func(host string) error {
				if !shardState[host].PingOk {
					err := fmt.Errorf("host %s is not healthy", host)
					app.logger.Error().Err(err).Msg("Resume replication")
					return err
				}
				node := app.shard.Get(host)
				err := node.ResumeReplication(app.ctx)
				if err != nil {
					app.logger.Error().Err(err).Msgf("Resume replication on %s", host)
					return err
				}
				app.logger.Info().Msgf("Switchover: replication on %s is now resumed", host)
				return nil
			}, activeNodes)
			combined := combineErrors(errsResume)
			if combined != nil {
				app.logger.Error().Err(combined).Msg("Resuming replication on desirable host get fail")
			}
			return "", "", fmt.Errorf("get desirable node for switchover: %s", err.Error())
		}
	} else {
		newMaster = mostRecent
	}
	return mostRecent, newMaster, nil
}

func (app *App) performSwitchover(shardState map[string]*HostState, activeNodes []string, switchover *Switchover, oldMaster string) error {
	app.enterCritical()
	defer app.exitCritical()
	if switchover.Progress == nil {
		switchover.Progress = new(SwitchoverProgress)
		switchover.Progress.Version = switchoverVersion
		switchover.Progress.Phase = 1
		err := app.updateSwitchover(switchover)
		if err != nil {
			return fmt.Errorf("setting initial switchover progress: %s", err.Error())
		}
	} else if switchover.Progress.Version != switchoverVersion {
		return fmt.Errorf("got incompatible switchover version %d (expected %d)", switchover.Progress.Version,
			switchoverVersion)
	}

	if switchover.To != "" {
		if !slices.Contains(activeNodes, switchover.To) {
			return fmt.Errorf("switchover: failed: replica %s is not active, can't switch to it", switchover.To)
		}
	}

	failoverQuorum := app.getFailoverQuorum(activeNodes)

	if switchover.Cause == CauseAuto && switchover.From == oldMaster {
		activeNodes = filterOut(activeNodes, []string{oldMaster})
	}

	app.logger.Info().Msg("Switchover: phase 1: make all shard nodes read-only")

	errsRO := runParallel(func(host string) error {
		if !shardState[host].PingOk {
			err := fmt.Errorf("host %s is not healthy", host)
			app.logger.Error().Err(err).Msg("Setting read-only")
			return err
		}
		node := app.shard.Get(host)
		err, rewriteErr := node.SetReadOnly(app.ctx, host == oldMaster)
		if err != nil {
			app.logger.Error().Err(err).Msgf("Setting %s read-only", host)
			return err
		}
		if rewriteErr != nil {
			app.logger.Warn().Err(rewriteErr).Msgf("Unable to rewrite config after making %s read-only", host)
		}
		app.logger.Info().Msgf("Switchover: host %s is read-only", host)
		return nil
	}, activeNodes)

	if err, ok := errsRO[oldMaster]; ok && err != nil && shardState[oldMaster].PingOk {
		return fmt.Errorf("failed to set old master %s read-only: %s", oldMaster, err.Error())
	}

	poisonPill, err := app.getPoisonPill()
	if err != nil && !errors.Is(err, dcs.ErrNotFound) {
		return fmt.Errorf("unable to get poison pill: %s", err.Error())
	}
	if !shardState[oldMaster].PingOk {
		needIssue := true
		if poisonPill != nil {
			if poisonPill.TargetHost == oldMaster {
				needIssue = false
			} else {
				err = app.clearPoisonPill()
				if err != nil {
					return fmt.Errorf("unable to clear stale poison pill: %s", err.Error())
				}
				poisonPill = nil
			}
		}
		if needIssue {
			err := app.issuePoisonPill(oldMaster)
			if err != nil {
				return fmt.Errorf("unable to issue poison pill for old master %s: %s", oldMaster, err.Error())
			}
		}
		if switchover.Cause != CauseAuto {
			app.waitPoisonPill(app.config.Valkey.WaitPoisonPillTimeout)
		}
	}

	app.logger.Info().Msg("Switchover: phase 2: stop replication")

	errsPause := runParallel(func(host string) error {
		if !shardState[host].PingOk {
			err := fmt.Errorf("host %s is not healthy", host)
			app.logger.Error().Err(err).Msg("Pausing replication")
			return err
		}
		rs := shardState[host].ReplicaState
		if (rs == nil || !rs.MasterLinkState) && !app.config.Valkey.TurnBeforeSwitchover {
			app.logger.Info().Msgf("Switchover: skipping replication pause on %s", host)
			return nil
		}
		node := app.shard.Get(host)
		err := node.PauseReplication(app.ctx)
		if err != nil {
			app.logger.Error().Err(err).Msgf("Pausing replication on %s", host)
			return err
		}
		app.logger.Info().Msgf("Switchover: replication on %s is now paused", host)
		return nil
	}, activeNodes)
	var aliveActiveNodes []string

	for _, host := range activeNodes {
		if errsRO[host] == nil && errsPause[host] == nil {
			if app.lacksData(shardState[host]) {
				app.logger.Warn().Msgf("Switchover: skipping %s as alive active node: user data check failed", host)
				continue
			}
			aliveActiveNodes = append(aliveActiveNodes, host)
		}
	}

	if len(aliveActiveNodes) < failoverQuorum {
		return fmt.Errorf("no failover quorum reached: %d nodes alive, %d required",
			len(aliveActiveNodes), failoverQuorum)
	}

	app.logger.Info().Msg("Switchover: phase 3: find most up-to-date host")

	states, err := app.getShardStateFromDB()
	if err != nil {
		return fmt.Errorf("no actual shard state: %s", err.Error())
	}

	var mostRecent string
	var newMaster string
	if switchover.Progress.Phase >= 3 {
		mostRecent = switchover.Progress.MostRecent
		newMaster = switchover.Progress.NewMaster
		if switchover.Progress.Phase == 3 {
			if app.lacksData(states[mostRecent]) {
				return fmt.Errorf("catch-up source %s failed the user data check", mostRecent)
			}
			if err := app.checkSwitchoverOffsets(states, mostRecent, true); err != nil {
				return err
			}
		}
	} else {
		mostRecent, newMaster, err = app.selectNewMaster(switchover, states, shardState, activeNodes)
		if err != nil {
			return err
		}
		switchover.Progress.MostRecent = mostRecent
		switchover.Progress.NewMaster = newMaster
		switchover.Progress.Phase = 3
		err := app.updateSwitchover(switchover)
		if err != nil {
			return fmt.Errorf("setting switchover progress on phase 3: %s", err.Error())
		}
	}

	if switchover.Progress.Phase < 5 {
		app.logger.Info().Msg("Switchover: phase 4: catch up")

		if newMaster != mostRecent && getOffset(states[newMaster]) != getOffset(states[mostRecent]) {
			recentNode := app.shard.Get(mostRecent)
			err = recentNode.PauseReplication(app.ctx)
			if err != nil {
				return err
			}

			err = app.changeMaster(newMaster, mostRecent)
			if err != nil {
				return err
			}

			err := app.waitForCatchup(newMaster, mostRecent)
			if err != nil {
				return err
			}
		}
	}

	shardState, err = app.getShardStateFromDB()
	if err != nil {
		return fmt.Errorf("update shard state during switchover: %s", err.Error())
	}
	if !shardState[newMaster].PingOk {
		return fmt.Errorf("new master %s suddenly became not available during switchover", newMaster)
	}

	app.logger.Info().Msg("Switchover: phase 5: promote selected host")

	if switchover.Progress.Phase != 6 {
		if app.lacksData(shardState[newMaster]) {
			return fmt.Errorf("new master %s failed the user data check (%d total keys)", newMaster, shardState[newMaster].KeysCount)
		}
		if !shardState[newMaster].IsMaster {
			if err := app.checkSwitchoverOffsets(shardState, newMaster, switchover.Progress.Phase == 5); err != nil {
				return err
			}
		}
		switchover.Progress.Phase = 5
		err := app.updateSwitchover(switchover)
		if err != nil {
			return fmt.Errorf("setting switchover progress on phase 5: %s", err.Error())
		}

		err = app.dcs.Set(pathMasterNode, newMaster)
		if err != nil {
			return fmt.Errorf("failed to set new master in dcs: %w", err)
		}

		poisonPill, err = app.getPoisonPill()
		if err != nil && !errors.Is(err, dcs.ErrNotFound) {
			return fmt.Errorf("unable to get poison pill: %s", err.Error())
		}
		needIssue := true
		if poisonPill != nil {
			if poisonPill.TargetHost == oldMaster {
				needIssue = false
			} else {
				err = app.clearPoisonPill()
				if err != nil {
					return fmt.Errorf("unable to clear stale poison pill: %s", err.Error())
				}
				poisonPill = nil
			}
		}
		if needIssue {
			err := app.issuePoisonPill(oldMaster)
			if err != nil {
				return fmt.Errorf("unable to issue poison pill for old master %s: %s", oldMaster, err.Error())
			}
		}
		if switchover.Cause != CauseAuto {
			app.waitPoisonPill(app.config.Valkey.WaitPoisonPillTimeout)
		}

		newMasterNode := app.shard.Get(newMaster)
		if len(aliveActiveNodes) == 1 || app.config.Valkey.AllowDataLoss {
			err, errConf := newMasterNode.SetReadWrite(app.ctx)
			if err != nil {
				return fmt.Errorf("unable to set %s available for write before promote: %s", newMaster, err.Error())
			}
			if errConf != nil {
				return fmt.Errorf("unable to rewrite config on %s before promote: %s", newMaster, errConf.Error())
			}
			err, errConf = newMasterNode.SetNumQuorumReplicas(app.ctx, 0)
			if err != nil {
				return fmt.Errorf("unable to set num quorum replicas to 0 on %s: %s", newMaster, err.Error())
			}
			if errConf != nil {
				return fmt.Errorf("unable to rewrite config on %s before promote: %s", newMaster, errConf.Error())
			}
		} else {
			expectedNumReplicas := app.getNumReplicasToWrite(aliveActiveNodes)
			err, errConf := newMasterNode.SetNumQuorumReplicas(app.ctx, expectedNumReplicas)
			if err != nil {
				return fmt.Errorf("unable to set num quorum replicas to %d on %s before promote: %s", expectedNumReplicas, newMaster, err.Error())
			}
			if errConf != nil {
				app.logger.Warn().Err(errConf).Msgf("Unable to rewrite config on %s after setting num quorum replicas before promote", newMaster)
			}
		}

		if app.config.Valkey.TurnBeforeSwitchover {
			var psyncNodes []string
			for _, host := range aliveActiveNodes {
				if host == newMaster {
					continue
				}
				if !shardState[newMaster].IsReplPaused {
					app.logger.Warn().Msgf("Unable to psync %s before promote: replication on new master is not paused", host)
					continue
				}
				if isPartialSyncPossible(shardState[host], shardState[newMaster]) {
					psyncNodes = append(psyncNodes, host)
				}
			}

			errs := runParallel(func(host string) error {
				if !shardState[host].PingOk {
					return nil
				}
				err := app.changeMaster(host, newMaster)
				if err != nil {
					return err
				}
				return nil
			}, psyncNodes)

			err := combineErrors(errs)
			if err != nil {
				app.logger.Warn().Err(err).Msg("Unable to psync some replicas before promote")
			}
		}
		deadline := time.Now().Add(app.config.Valkey.WaitPromoteTimeout)
		forceDeadline := time.Now().Add(app.config.Valkey.WaitPromoteForceTimeout)
		promoted := false
		for time.Now().Before(deadline) {
			err = app.promote(newMaster, oldMaster, shardState, forceDeadline)
			if err != nil {
				return fmt.Errorf("promote new master %s failed: %s", newMaster, err.Error())
			}
			time.Sleep(1 * time.Second)
			if app.mode == modeCluster {
				hasSlots, err := newMasterNode.HasClusterSlots(app.ctx)
				if err != nil {
					return fmt.Errorf("check for slots during switchover after promote: %s", err.Error())
				}
				if !hasSlots {
					app.logger.Warn().Msgf("Switchover: phase 5: %s has no slots assigned, trying again", newMaster)
					continue
				}
			}
			shardState, err = app.getShardStateFromDB()
			if err != nil {
				return fmt.Errorf("update shard state during switchover after promote: %s", err.Error())
			}
			if shardState[newMaster].IsMaster {
				promoted = true
				break
			}
			app.logger.Warn().Msgf("Switchover: phase 5: %s is still replica, trying again", newMaster)
		}
		if !promoted {
			return fmt.Errorf("promote new master %s failed: deadline reached", newMaster)
		}
	}

	switchover.Progress.Phase = 6
	err = app.updateSwitchover(switchover)
	if err != nil {
		return fmt.Errorf("setting switchover progress on phase 6: %s", err.Error())
	}

	app.logger.Info().Msg("Switchover: phase 6: turn replicas")

	var psyncNodes []string
	for _, host := range aliveActiveNodes {
		if host == newMaster {
			continue
		}
		if isPartialSyncPossible(shardState[host], shardState[newMaster]) {
			psyncNodes = append(psyncNodes, host)
		}
	}

	psyncActiveNodes := make([]string, len(psyncNodes))
	copy(psyncActiveNodes, psyncNodes)
	psyncActiveNodes = append(psyncActiveNodes, newMaster)
	sort.Strings(psyncActiveNodes)

	err = app.dcs.Set(pathActiveNodes, psyncActiveNodes)
	if err != nil {
		return fmt.Errorf("unable to update active nodes in dcs: %s", psyncActiveNodes)
	}

	newMasterNode := app.shard.Get(newMaster)

	app.repairMaster(newMasterNode, psyncActiveNodes, shardState[newMaster])

	if app.mode == modeSentinel {
		shardState, err = app.getShardStateFromDB()
		if err == nil {
			sentiCacheUpdateErrs := runParallel(func(host string) error {
				sentiCacheNode, err := valkey.NewRemoteSentiCacheNode(app.config, host, app.logger)
				if err != nil {
					return err
				}
				return app.updateCache(shardState, sentiCacheNode)
			}, activeNodes)
			combined := combineErrors(sentiCacheUpdateErrs)
			if combined != nil {
				app.logger.Warn().Err(combined).Msg("Unable to notify all senticache nodes on new master")
			}
		} else {
			app.logger.Warn().Err(err).Msg("Unable to get state for senticache nodes notify on new master")
		}
	}

	errs := runParallel(func(host string) error {
		if host == newMaster || !shardState[host].PingOk {
			return nil
		}
		err := app.changeMaster(host, newMaster)
		if err != nil {
			return err
		}
		return nil
	}, psyncActiveNodes)

	return combineErrors(errs)
}
