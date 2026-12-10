package miner

import (
	"context"
	"fmt"
	"github.com/zondax/fil-parser/tools"
	"strings"

	"github.com/zondax/golem/pkg/logger"

	"github.com/filecoin-project/go-address"
	"github.com/filecoin-project/go-state-types/manifest"
	filTypes "github.com/filecoin-project/lotus/chain/types"
	"github.com/zondax/fil-parser/metrics"
	"github.com/zondax/fil-parser/parser"
	"github.com/zondax/fil-parser/parser/helper"
	"github.com/zondax/fil-parser/tools/common"
	"github.com/zondax/fil-parser/types"
)

type EventGenerator interface {
	GenerateMinerEvents(ctx context.Context, transactions []*types.Transaction, tipsetCid string, tipsetKey filTypes.TipSetKey) (*types.MinerEvents, error)
}

var _ EventGenerator = &eventGenerator{}

// EventIds are the id trackers of miner_info and miner_sectors events (see
// tools.EventIds). GenerateMinerEvents makes ids unique across the
// transactions of one call. A caller that parses one tipset in several calls
// (sub-batches) creates one EventIds per tipset and attaches it to the context
// of every call with WithEventIds: ids are then unique across the whole tipset
// and the same as if it had been parsed in one call. An EventIds is not safe
// for concurrent use; the calls sharing it must run one after the other.
type EventIds struct {
	info    *tools.EventIds
	sectors *tools.EventIds
}

func NewEventIds() *EventIds {
	return &EventIds{info: tools.NewEventIds(), sectors: tools.NewEventIds()}
}

type eventIdsContextKey struct{}

// WithEventIds returns a context whose miner event generation uses ids instead
// of trackers scoped to the call.
func WithEventIds(parent context.Context, ids *EventIds) context.Context {
	return context.WithValue(parent, eventIdsContextKey{}, ids)
}

func eventIdsFromContext(ctx context.Context) (*EventIds, bool) {
	ids, ok := ctx.Value(eventIdsContextKey{}).(*EventIds)
	return ids, ok && ids != nil
}

type eventGenerator struct {
	helper  *helper.Helper
	logger  *logger.Logger
	metrics *minerMetricsClient
	config  parser.Config
}

func NewEventGenerator(helper *helper.Helper, logger *logger.Logger, metrics metrics.MetricsClient, config parser.Config) EventGenerator {
	return &eventGenerator{
		helper:  helper,
		logger:  logger,
		metrics: newClient(metrics, "miner"),
		config:  config,
	}
}

func (eg *eventGenerator) GenerateMinerEvents(ctx context.Context, transactions []*types.Transaction, tipsetCid string, tipsetKey filTypes.TipSetKey) (*types.MinerEvents, error) {
	events := &types.MinerEvents{
		MinerInfo:    []*types.MinerInfo{},
		MinerSectors: []*types.MinerSectorEvent{},
	}

	ids, ok := eventIdsFromContext(ctx)
	if !ok {
		ids = NewEventIds()
	}
	minerInfoIds, minerSectorsIds := ids.info, ids.sectors
	for _, tx := range transactions {
		if !common.IsTxSuccess(tx) {
			eg.logger.Debug("failed tx found, skipping it")
			continue
		}

		actorAddress := tx.TxTo
		// this is executed by(from) the miner actor
		if tx.TxType == parser.MethodUpdateClaimedPower || tx.TxType == parser.TotalFeeOp {
			actorAddress = tx.TxFrom
		}

		addr, err := address.NewFromString(actorAddress)
		if err != nil {
			return nil, fmt.Errorf("could not parse address. err: %w", err)
		}

		// #nosec G115
		actorName, err := common.GetActorNameFromAddress(ctx, eg.helper, addr, int64(tx.Height), tipsetKey, true)
		if err != nil {
			_ = eg.metrics.UpdateActorNameFromAddressMetric()
			return nil, err
		}

		if !eg.isMinerStateMessage(actorName, tx.TxType) {
			continue
		}

		minerInfo, err := eg.createMinerInfo(ctx, tx, tipsetCid, actorAddress)
		if err != nil {
			return nil, fmt.Errorf("could not create miner info. err: %w", err)
		}

		minerInfo.ID = minerInfoIds.Unique(minerInfo.ID, tx.Id)
		events.MinerInfo = append(events.MinerInfo, minerInfo)

		if eg.isMinerSectorMessage(actorName, tx.TxType) {
			minerSectors, err := eg.createSectorEvents(ctx, tx, tipsetCid)
			if err != nil {
				return nil, fmt.Errorf("could not create miner sector. err: %w", err)
			}
			for i := range minerSectors {
				minerSectors[i].ID = minerSectorsIds.Unique(minerSectors[i].ID, tx.Id)
			}
			events.MinerSectors = append(events.MinerSectors, minerSectors...)
		}
	}

	return events, nil
}

func (eg *eventGenerator) isMinerStateMessage(actorName, txType string) bool {
	switch {
	case strings.Contains(actorName, manifest.MinerKey):
		return !strings.EqualFold(txType, parser.MethodOnDeferredCronEvent)
	case strings.EqualFold(txType, parser.MethodAwardBlockReward):
		return true
	case strings.EqualFold(txType, parser.MethodUpdateClaimedPower):
		return true
	case strings.EqualFold(txType, parser.MethodOnMinerSectorsTerminate),
		strings.EqualFold(txType, parser.MethodPublishStorageDeals),
		strings.EqualFold(txType, parser.MethodPublishStorageDealsExported),
		strings.EqualFold(txType, parser.MethodActivateDeals):
		return true
	case strings.EqualFold(txType, parser.MethodCurrentTotalPower):
		return true
	case strings.EqualFold(txType, parser.MethodThisEpochReward):
		return true
	}

	return false
}
