package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/metal-stack/metal-bmc/internal/leases"
)

type Config struct {
	// Valid log levels are: DEBUG, INFO, WARN, ERROR, FATAL
	LogLevel    string `required:"false" default:"debug" desc:"set log level" split_words:"true"`
	PartitionID string `required:"true" desc:"set the partition ID" envconfig:"partition_id"`

	// ipmi details reporting parameters
	LeaseFile       string        `required:"false" default:"/var/lib/dhcp/dhcpd.leases" desc:"the dhcp lease file to read, for the kea format this is usually /var/lib/kea/kea-leases4.csv" split_words:"true"`
	LeaseFormat     string        `required:"false" default:"isc" desc:"the format of the dhcp lease file, either isc or kea" split_words:"true"`
	ReportInterval  time.Duration `required:"false" default:"5m" desc:"the interval for periodical reports" split_words:"true"`
	MetalAPIURL     *url.URL      `required:"true" desc:"endpoint for the metal-api" envconfig:"metal_api_url"`
	MetalAPIHMACKey string        `required:"true" desc:"the preshared key for the hmac calculation" envconfig:"metal_api_hmac_key"`
	IpmiPort        int           `required:"false" default:"623" desc:"the ipmi port" split_words:"true"`
	IpmiUser        string        `required:"false" default:"ADMIN" desc:"the ipmi user" split_words:"true"`
	IpmiPassword    string        `required:"false" default:"ADMIN" desc:"the ipmi password" split_words:"true"`
	IgnoreMacs      []string      `required:"false" desc:"mac addresses to ignore" split_words:"true"`
	AllowedCidrs    []string      `required:"false" default:"0.0.0.0/0" desc:"filters dhcp leases" split_words:"true"`
	StaticHosts     []string      `required:"false" desc:"a static BMC host list that is used in addition to the addresses discovered from the dhcpd lease list. must be in the form <mac>-<ip>" split_words:"true"`

	// metal-apiserver (v2) configuration items
	MetalAPIServerURL string `required:"true" desc:"endpoint for the metal-apiserver" envconfig:"metal_apiserver_url"`
	TokenFile         string `required:"true"  desc:"the token file for metal-apiserver communication" envconfig:"metal_apiserver_token_file"`

	// NSQ connection parameters
	MQAddress           string        `required:"false" default:"localhost:4150" desc:"set the nsqd server address" envconfig:"mq_address"`
	MQCACertFile        string        `required:"false" default:"" desc:"the CA certificate file for verifying MQ certificate" envconfig:"mq_ca_cert_file"`
	MQClientCertFile    string        `required:"false" default:"" desc:"the client certificate file for accessing MQ" envconfig:"mq_client_cert_file"`
	MQClientCertKeyFile string        `required:"false" default:"" desc:"the client certificate key file for accessing MQ" envconfig:"mq_client_cert_key_file"`
	MQLogLevel          string        `required:"false" default:"warn" desc:"sets the MQ loglevel (debug, info, warn, error)" envconfig:"mq_loglevel"`
	MachineTopic        string        `required:"false" default:"machine" desc:"set the machine topic name" split_words:"true"`
	MachineTopicTTL     time.Duration `required:"false" default:"30s" desc:"sets the TTL for MachineTopic" envconfig:"machine_topic_ttl"`

	// Console Proxy parameters
	ConsolePort       int    `required:"false" default:"3333" desc:"defines the port where to listen for incoming console connections from metal-console" envconfig:"console_port"`
	ConsoleCACertFile string `required:"false" default:"ca.pem" desc:"ca cert file" envconfig:"console_ca_cert_file"`
	ConsoleCertFile   string `required:"false" default:"cert.pem" desc:"cert file" envconfig:"console_cert_file"`
	ConsoleKeyFile    string `required:"false" default:"key.pem" desc:"key file" envconfig:"console_key_file"`
}

type StaticHost struct {
	IP  string
	Mac string
}

func (c *Config) Validate() error {
	for _, cidr := range c.AllowedCidrs {
		_, err := netip.ParsePrefix(cidr)
		if err != nil {
			return err
		}
	}

	if _, err := c.ParseStaticHosts(); err != nil {
		return err
	}

	if _, err := c.GetLeaseFormat(); err != nil {
		return err
	}

	return nil
}

// GetLeaseFormat returns the configured dhcp lease file format.
func (c *Config) GetLeaseFormat() (leases.Format, error) {
	return leases.ParseFormat(c.LeaseFormat)
}

func (c *Config) ParseStaticHosts() ([]*StaticHost, error) {
	var staticHosts []*StaticHost

	for _, host := range c.StaticHosts {
		mac, ip, ok := strings.Cut(host, ";")
		if !ok {
			return nil, errors.New("static hosts must be provided in the form <mac>;<ip>")
		}

		if _, err := net.ParseMAC(mac); err != nil {
			return nil, fmt.Errorf("unable to parse mac address: %w", err)
		}

		if _, err := netip.ParseAddr(ip); err != nil {
			return nil, fmt.Errorf("unable to parse ip address: %w", err)
		}

		staticHosts = append(staticHosts, &StaticHost{
			IP:  ip,
			Mac: mac,
		})
	}

	return staticHosts, nil
}
