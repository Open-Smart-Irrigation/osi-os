package main

import (
	"encoding/json"
	"errors"
	"os"
)

const cloudBrokerNodeID = "ec43625ea99685a6"

type cloudCredentials struct {
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
}

type cloudConnect struct {
	ClientID string `json:"clientid"`
	cloudCredentials
}

func resolveCloudConnect(eui, password string) (cloudConnect, error) {
	file := imagePath("/data/db/osi-edge-cloud-connect.json")
	var previous cloudConnect
	data, err := os.ReadFile(file)
	switch {
	case errors.Is(err, os.ErrNotExist):
		previous, err = readNodeRedCloudConnect()
	case err == nil:
		if json.Unmarshal(data, &previous) != nil || previous.ClientID == "" {
			return cloudConnect{}, errors.New("invalid edge cloud CONNECT state")
		}
	}
	if err != nil {
		return cloudConnect{}, err
	}

	next := previous
	if eui != "" {
		next.ClientID = "device_" + eui
	}
	if eui != "" && password != "" {
		next.cloudCredentials = cloudCredentials{User: eui, Password: password}
	}
	if next != previous {
		data, err := json.Marshal(next)
		if err != nil {
			return cloudConnect{}, err
		}
		if err := writePrivateFile(file, data); err != nil {
			return cloudConnect{}, err
		}
	}
	return next, nil
}

func readNodeRedCloudConnect() (cloudConnect, error) {
	connect := cloudConnect{ClientID: "device_${DEVICE_EUI}"}
	var flows []struct {
		ID       string `json:"id"`
		ClientID string `json:"clientid"`
	}
	data, err := readOptionalCloudFile("/srv/node-red/flows.json")
	if err != nil {
		return cloudConnect{}, err
	}
	if json.Unmarshal(data, &flows) == nil {
		for _, node := range flows {
			if node.ID == cloudBrokerNodeID && node.ClientID != "" {
				connect.ClientID = node.ClientID
				break
			}
		}
	}
	data, err = readOptionalCloudFile("/srv/node-red/flows_cred.json")
	if err != nil {
		return cloudConnect{}, err
	}
	var credentials map[string]cloudCredentials
	if json.Unmarshal(data, &credentials) == nil {
		connect.cloudCredentials = credentials[cloudBrokerNodeID]
	}
	return connect, nil
}

func readOptionalCloudFile(path string) ([]byte, error) {
	data, err := os.ReadFile(imagePath(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}
