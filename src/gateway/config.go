package factory

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type uartConfig struct {
	Port      string `json:"port"`
	USBSerial string `json:"usb_serial_number"`
	Baud      int    `json:"baud"`
	Newline   string `json:"newline"`
}

type sshConfig struct {
	Enabled      bool   `json:"enabled"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	User         string `json:"user"`
	RemotePort   int    `json:"remote_port"`
	IdentityFile string `json:"identity_file"`
	KnownHosts   string `json:"known_hosts"`
}

type config struct {
	UART uartConfig `json:"uart"`
	SSH  sshConfig  `json:"ssh"`
}

var comName = regexp.MustCompile(`^COM[1-9][0-9]*$`)

func loadConfig(path string) (config, error) {
	settings := config{UART: uartConfig{Baud: 115200, Newline: "cr"},
		SSH: sshConfig{Port: 22, RemotePort: defaultPort, IdentityFile: "keys/station_ed25519", KnownHosts: "keys/known_hosts"}}
	file, err := os.Open(path)
	if err != nil {
		return settings, err
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 64<<10))
	decoder.DisallowUnknownFields()
	parsed := &settings
	if err := decoder.Decode(&parsed); err != nil {
		return settings, err
	}
	if parsed == nil {
		return settings, errors.New("config.json 須為 JSON 物件")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return settings, errors.New("config.json 只能包含一個 JSON 物件")
	}
	uart := &settings.UART
	uart.Port = strings.ToUpper(strings.TrimSpace(uart.Port))
	uart.USBSerial = strings.TrimSpace(uart.USBSerial)
	if uart.Port != "" && !comName.MatchString(uart.Port) {
		return settings, errors.New("uart.port 請填 COM 埠名稱或留空")
	}
	if uart.Port != "" && uart.USBSerial != "" {
		return settings, errors.New("uart.port 與 uart.usb_serial_number 請擇一")
	}
	if !validUARTSettings(uart.Baud, uart.Newline) {
		return settings, errors.New("UART 速率須為正整數，newline 可填 cr、lf 或 crlf")
	}
	ssh := &settings.SSH
	if ssh.Enabled {
		ssh.Host, ssh.User = strings.TrimSpace(ssh.Host), strings.TrimSpace(ssh.User)
		if ssh.Host == "" || strings.ContainsAny(ssh.Host, " /\\\t\r\n[]") || ssh.User == "" {
			return settings, errors.New("請填工廠可連線的 SSH 主機名稱或 IP，以及專用帳號")
		}
		if ssh.Port < 1 || ssh.Port > 65535 || ssh.RemotePort < 1 || ssh.RemotePort > 65535 {
			return settings, errors.New("SSH 連線埠與遠端埠須在 1～65535")
		}
		base := filepath.Dir(path)
		for _, candidate := range []*string{&ssh.IdentityFile, &ssh.KnownHosts} {
			if *candidate == "" {
				return settings, errors.New("請填 SSH 私鑰與 known_hosts 的路徑")
			}
			if !filepath.IsAbs(*candidate) {
				*candidate = filepath.Join(base, *candidate)
			}
		}
	}
	return settings, nil
}

func validUARTSettings(baud int, newline string) bool {
	_, validNewline := endings[newline]
	return baud > 0 && baud <= 1<<31-1 && validNewline
}

type portInfo struct {
	name, description, serial string
	usb                       bool
}

func choosePort(ports []portInfo, settings uartConfig) int {
	selected := -1
	for i, port := range ports {
		match := port.usb
		switch {
		case settings.Port != "":
			match = strings.EqualFold(port.name, settings.Port)
		case settings.USBSerial != "":
			match = port.serial == settings.USBSerial
		}
		if match {
			if selected >= 0 {
				return -1
			}
			selected = i
		}
	}
	return selected
}
