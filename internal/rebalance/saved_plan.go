package rebalance

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

type PlanPolicy struct {
	Type       string             `json:"type"`
	Parameters map[string]float64 `json:"parameters,omitempty"`
}

type PlanOutput struct {
	Path      string
	Policy    PlanPolicy
	ShardUIDs map[string]string
}

type SavedPlan struct {
	Version   int               `json:"version"`
	Policy    PlanPolicy        `json:"policy"`
	ShardUIDs map[string]string `json:"shardUIDs"`
	Inventory Inventory         `json:"inventory"`
	Moves     []Move            `json:"moves"`
}

func savePlan(output PlanOutput, inventory Inventory, moves []Move) error {
	if moves == nil {
		moves = []Move{}
	}
	data, err := json.MarshalIndent(SavedPlan{
		Version: 1, Policy: output.Policy, ShardUIDs: output.ShardUIDs,
		Inventory: inventory, Moves: moves,
	}, "", "  ")
	if err != nil {
		return err
	}

	data = append(data, '\n')
	file, err := os.OpenFile(output.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	n, writeErr := file.Write(data)
	if writeErr == nil && n != len(data) {
		writeErr = io.ErrShortWrite
	}
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		if removeErr := os.Remove(output.Path); removeErr != nil {
			return errors.Join(err, fmt.Errorf("remove incomplete plan: %w", removeErr))
		}
		return err
	}
	return nil
}
