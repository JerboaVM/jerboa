package compose

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// ServiceMap maps service name to its definition.
type ServiceMap map[string]Service

// UnmarshalYAML decodes the services as a plain mapping does, and names the
// service a decoding error is about: the errors of Service.UnmarshalYAML
// only know the field.
func (m *ServiceMap) UnmarshalYAML(n *yaml.Node) error {
	var plain map[string]Service
	if err := n.Decode(&plain); err != nil {
		if n.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(n.Content); i += 2 {
				var svc Service
				if n.Content[i+1].Decode(&svc) != nil {
					return fmt.Errorf("service %q: %w", n.Content[i].Value, err)
				}
			}
		}
		return fmt.Errorf("services: %w", err)
	}
	*m = plain
	return nil
}

// UnmarshalYAML accepts the forms Docker Compose allows for a service's
// fields that are either a list or a mapping (networks, environment,
// depends_on) and turns them into the list form the rest of the code reads.
// The runtime has one NIC; additional network attachments are rejected by
// validate rather than ignored.
func (s *Service) UnmarshalYAML(n *yaml.Node) error {
	type plain Service
	if n.Kind != yaml.MappingNode {
		if err := n.Decode((*plain)(s)); err != nil {
			return fmt.Errorf("not a mapping: %w", err)
		}
		return nil
	}
	clone := *n
	clone.Content = append([]*yaml.Node(nil), n.Content...)
	for i := 0; i+1 < len(clone.Content); i += 2 {
		value := clone.Content[i+1]
		if value.Kind != yaml.MappingNode {
			continue
		}
		var err error
		switch clone.Content[i].Value {
		case "networks":
			var extra []*yaml.Node
			clone.Content[i+1], extra, err = networkAttachments(value)
			clone.Content = append(clone.Content, extra...)
		case "environment":
			clone.Content[i+1], err = environmentMapping(value)
		case "depends_on":
			clone.Content[i+1], err = dependsOnMapping(value)
		}
		if err != nil {
			return err
		}
	}
	if err := clone.Decode((*plain)(s)); err != nil {
		return fieldError(&clone, err)
	}
	// A name without a value takes its value from the host in Docker
	// Compose. Compose files are read by the daemon too, which must not hand
	// a service its own environment, so such a variable is left unset, as
	// Docker Compose does when the host does not set it.
	env := s.Environment[:0:0]
	for _, kv := range s.Environment {
		if strings.Contains(kv, "=") {
			env = append(env, kv)
		}
	}
	if s.Environment != nil {
		s.Environment = env
	}
	return nil
}

// fieldError names the service field that failed to decode: yaml.v3 only
// reports a line and the Go type it could not fill.
func fieldError(service *yaml.Node, err error) error {
	type plain Service
	for i := 0; i+1 < len(service.Content); i += 2 {
		one := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: service.Content[i : i+2]}
		var probe plain
		if one.Decode(&probe) != nil {
			return fmt.Errorf("field %q: %w", service.Content[i].Value, err)
		}
	}
	return err
}

// environmentMapping turns `NAME: value` pairs into NAME=value entries.
// Scalars keep the text they were written with (8080, true, 1.5); a null
// value is the name alone, which UnmarshalYAML leaves unset.
func environmentMapping(m *yaml.Node) (*yaml.Node, error) {
	list := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for j := 0; j+1 < len(m.Content); j += 2 {
		key, val := m.Content[j], m.Content[j+1]
		if key.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("field \"environment\": line %d: a variable name must be a string", key.Line)
		}
		entry := key.Value
		switch {
		case val.Kind == yaml.ScalarNode && val.Tag == "!!null":
		case val.Kind == yaml.ScalarNode:
			entry += "=" + val.Value
		default:
			return nil, fmt.Errorf("field \"environment\": line %d: %s must be a string, number, boolean or null", val.Line, key.Value)
		}
		list.Content = append(list.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: entry})
	}
	return list, nil
}

// dependsOnMapping accepts Compose's long form of depends_on. Services start
// in dependency order, which is the service_started condition; other
// conditions are refused rather than silently weakened.
func dependsOnMapping(m *yaml.Node) (*yaml.Node, error) {
	list := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for j := 0; j+1 < len(m.Content); j += 2 {
		var dep struct {
			Condition string `yaml:"condition"`
		}
		if err := m.Content[j+1].Decode(&dep); err != nil {
			return nil, fmt.Errorf("field \"depends_on\": %w", err)
		}
		if dep.Condition != "" && dep.Condition != "service_started" {
			return nil, fmt.Errorf("field \"depends_on\": line %d: condition %q is not supported (only service_started)", m.Content[j+1].Line, dep.Condition)
		}
		list.Content = append(list.Content, m.Content[j])
	}
	return list, nil
}

// networkAttachments turns Compose's attachment mapping into the network list
// plus the ip and aliases fields it sets on the service.
func networkAttachments(attachments *yaml.Node) (*yaml.Node, []*yaml.Node, error) {
	list := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	var extra []*yaml.Node
	for j := 0; j+1 < len(attachments.Content); j += 2 {
		list.Content = append(list.Content, attachments.Content[j])
		var a struct {
			Aliases []string `yaml:"aliases"`
			IP      string   `yaml:"ipv4_address"`
		}
		if err := attachments.Content[j+1].Decode(&a); err != nil {
			return nil, nil, fmt.Errorf("compose network YAML: %w", err)
		}
		if a.IP != "" {
			extra = append(extra, &yaml.Node{Kind: yaml.ScalarNode, Value: "ip"}, &yaml.Node{Kind: yaml.ScalarNode, Value: a.IP})
		}
		if len(a.Aliases) > 0 {
			v := &yaml.Node{}
			if err := v.Encode(a.Aliases); err != nil {
				return nil, nil, fmt.Errorf("compose network YAML: %w", err)
			}
			extra = append(extra, &yaml.Node{Kind: yaml.ScalarNode, Value: "aliases"}, v)
		}
	}
	return list, extra, nil
}
