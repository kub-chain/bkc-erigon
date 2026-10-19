// Copyright 2026 The Erigon Authors
// This file is part of Erigon.
//
// Erigon is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Erigon is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Erigon. If not, see <http://www.gnu.org/licenses/>.

package chain

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/erigontech/erigon/execution/protocol/params"
)

// Description returns a multi-line, human-readable banner of the chain
// configuration, in the same layout as BKC go-ethereum prints at startup, so an
// operator can compare the two clients' logs line by line.
func (c *Config) Description() string {
	var b strings.Builder

	network := c.ChainName
	if network == "" {
		network = "unknown"
	}
	fmt.Fprintf(&b, "Chain ID:  %v (%s)\n", c.ChainID, network)
	if c.Clique != nil {
		b.WriteString("Consensus: Clique (kubchain-proof-of-stake)\n")
	} else {
		fmt.Fprintf(&b, "Consensus: %s\n", c.getEngine())
	}
	b.WriteString("\n")

	b.WriteString("Hard forks (block based):\n")
	fmt.Fprintf(&b, " - Homestead:                   #%-8v\n", c.HomesteadBlock)
	if c.DAOForkBlock != nil {
		fmt.Fprintf(&b, " - DAO Fork:                    #%-8v\n", c.DAOForkBlock)
	}
	fmt.Fprintf(&b, " - Tangerine Whistle (EIP 150): #%-8v\n", c.TangerineWhistleBlock)
	fmt.Fprintf(&b, " - Spurious Dragon/1 (EIP 155): #%-8v\n", c.SpuriousDragonBlock)
	fmt.Fprintf(&b, " - Spurious Dragon/2 (EIP 158): #%-8v\n", c.SpuriousDragonBlock)
	fmt.Fprintf(&b, " - Byzantium:                   #%-8v\n", c.ByzantiumBlock)
	fmt.Fprintf(&b, " - Constantinople:              #%-8v\n", c.ConstantinopleBlock)
	fmt.Fprintf(&b, " - Petersburg:                  #%-8v\n", c.PetersburgBlock)
	fmt.Fprintf(&b, " - Istanbul:                    #%-8v\n", c.IstanbulBlock)
	// BKC forks sit between Istanbul and Berlin, in the order the fork-order
	// check enforces. They are optional, so only scheduled ones are listed.
	if c.ErawanBlock != nil {
		fmt.Fprintf(&b, " - Erawan:                      #%-8v\n", *c.ErawanBlock)
	}
	if c.ChaophrayaBlock != nil {
		fmt.Fprintf(&b, " - Chaophraya:                  #%-8v\n", *c.ChaophrayaBlock)
	}
	if c.ChaophrayaBangkokBlock != nil {
		fmt.Fprintf(&b, " - Chaophraya Bangkok:          #%-8v\n", *c.ChaophrayaBangkokBlock)
	}
	if c.LausanneBlock != nil {
		fmt.Fprintf(&b, " - Lausanne:                    #%-8v\n", *c.LausanneBlock)
	}
	if c.BaselBlock != nil && c.BaselBlock.Block != nil {
		fmt.Fprintf(&b, " - Basel:                       #%-8v (block period %ds)\n", *c.BaselBlock.Block, c.BaselBlock.Period)
	}
	if c.ZurichBlock != nil && c.ZurichBlock.Block != nil {
		fmt.Fprintf(&b, " - Zurich:                      #%-8v (block period %ds)\n", *c.ZurichBlock.Block, c.ZurichBlock.Period)
	}
	if c.MuirGlacierBlock != nil {
		fmt.Fprintf(&b, " - Muir Glacier:                #%-8v\n", c.MuirGlacierBlock)
	}
	if c.BerlinBlock != nil {
		fmt.Fprintf(&b, " - Berlin:                      #%-8v\n", c.BerlinBlock)
	}
	if c.LondonBlock != nil {
		fmt.Fprintf(&b, " - London:                      #%-8v\n", c.LondonBlock)
	}
	if c.ArrowGlacierBlock != nil {
		fmt.Fprintf(&b, " - Arrow Glacier:               #%-8v\n", c.ArrowGlacierBlock)
	}
	if c.GrayGlacierBlock != nil {
		fmt.Fprintf(&b, " - Gray Glacier:                #%-8v\n", c.GrayGlacierBlock)
	}

	// The timestamp-based section is only printed when a timestamp fork is set.
	var tb strings.Builder
	if c.ShanghaiTime != nil {
		fmt.Fprintf(&tb, " - Shanghai:                    @%-10v\n", c.ShanghaiTime)
	}
	// Blob parameters come from the blobSchedule keys GetBlobConfig reads, with
	// the same Cancun/Prague defaults.
	timeForks := []struct {
		name, key string
		time      *big.Int
		def       *params.BlobConfig
	}{
		{"Cancun", "cancun", c.CancunTime, &params.DefaultCancunBlobConfig},
		{"Prague", "prague", c.PragueTime, &params.DefaultPragueBlobConfig},
		{"Osaka", "osaka", c.OsakaTime, nil},
		{"BPO1", "bpo1", c.Bpo1Time, nil},
		{"BPO2", "bpo2", c.Bpo2Time, nil},
		{"BPO3", "bpo3", c.Bpo3Time, nil},
		{"BPO4", "bpo4", c.Bpo4Time, nil},
		{"BPO5", "bpo5", c.Bpo5Time, nil},
		{"Amsterdam", "gloas", c.AmsterdamTime, nil},
	}
	for _, f := range timeForks {
		if f.time == nil {
			continue
		}
		blob := f.def
		if v, ok := c.BlobSchedule[f.key]; ok {
			blob = v
		}
		fmt.Fprintf(&tb, " - %-29s@%-10v blob: (%s)\n", f.name+":", f.time, blobConfigString(blob))
	}
	if tb.Len() > 0 {
		b.WriteString("\nHard forks (timestamp based):\n")
		b.WriteString(tb.String())
	}

	// On BKC, London is KIP-1559. These are only the seed values: the London
	// block writes them into the StakeManager, and from then on the engine reads
	// whatever governance has set on chain.
	if c.Clique != nil && c.ChaophrayaBlock != nil && c.LondonBlock != nil {
		b.WriteString("\nKIP-1559 seed values (written at the London block; governed on chain afterwards):\n")
		fmt.Fprintf(&b, " - Elasticity multiplier:       %v\n", params.ElasticityMultiplier)
		fmt.Fprintf(&b, " - Base fee:                    %v wei\n", params.InitialBaseFee)
		fmt.Fprintf(&b, " - Base fee change denominator: %v\n", params.BaseFeeChangeDenominator)
		fmt.Fprintf(&b, " - Burn ratio:                  %v (hundredths of a percent)\n", params.BurnRatio)
		if params.BurnCap == 0 {
			fmt.Fprintf(&b, " - Burn cap:                    %v (uncapped)\n", params.BurnCap)
		} else {
			fmt.Fprintf(&b, " - Burn cap:                    %v wei\n", params.BurnCap)
		}
	}

	return b.String()
}

func blobConfigString(bc *params.BlobConfig) string {
	if bc == nil {
		return "nil"
	}
	return fmt.Sprintf("target: %d, max: %d, fraction: %d", bc.Target, bc.Max, bc.BaseFeeUpdateFraction)
}
