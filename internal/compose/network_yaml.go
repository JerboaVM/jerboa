package compose

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

func (n *Network) UnmarshalYAML(node *yaml.Node) error {
	type plain Network
	var value struct {
		plain `yaml:",inline"`
		IPAM  struct {
			Config []struct {
				Subnet  string `yaml:"subnet"`
				Gateway string `yaml:"gateway"`
			} `yaml:"config"`
		} `yaml:"ipam"`
	}
	if err := node.Decode(&value); err != nil {
		return fmt.Errorf("compose network YAML: %w", err)
	}
	if len(value.IPAM.Config) > 1 {
		return fmt.Errorf("one IPv4 IPAM subnet is supported")
	}
	if len(value.IPAM.Config) == 1 {
		c := value.IPAM.Config[0]
		if c.Gateway != "" {
			return fmt.Errorf("custom Compose IPAM gateway is unsupported; gateway is the first subnet host")
		}
		value.Subnet = c.Subnet
	}
	*n = Network(value.plain)
	return nil
}
