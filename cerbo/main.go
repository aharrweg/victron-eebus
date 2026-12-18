package main

import (
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	eebusapi "github.com/enbility/eebus-go/api"
	"github.com/enbility/eebus-go/service"
	shipapi "github.com/enbility/ship-go/api"
	shipcert "github.com/enbility/ship-go/cert"
	spineapi "github.com/enbility/spine-go/api"
	spinemodel "github.com/enbility/spine-go/model"
	"github.com/enbility/spine-go/spine"
)

// Version ist standardmäßig auf 1.1.0 gesetzt und kann optional beim Build per -ldflags überschrieben werden
var Version = "1.1.0"

const (
	CertDir      = "/data/apps/eebus/cert"
	MqttBroker   = "tcp://127.0.0.1:1883"
	ServiceName  = "VictronCerboEEBUS"
	Manufacturer = "VictronCommunity"
	DeviceModel  = "CerboGX-EEBUS"
)

type ServiceHandler struct {
	mqttClient    mqtt.Client
	srv           eebusapi.ServiceInterface
	knownSkis     map[string]bool
	connectedSkis map[string]bool
	knownSkisMux  sync.Mutex
	localSki      string
}

func (h *ServiceHandler) publishJSON(topic string, retained bool, data any) {
	if h.mqttClient == nil || !h.mqttClient.IsConnected() {
		return
	}
	payload, err := json.Marshal(data)
	if err == nil {
		h.mqttClient.Publish(topic, 0, retained, payload)
		log.Printf("[MQTT OK] Nachricht an '%s' gesendet.", topic)
	}
}

func (h *ServiceHandler) isAnyRemoteConnected() bool {
	h.knownSkisMux.Lock()
	defer h.knownSkisMux.Unlock()
	return len(h.connectedSkis) > 0
}

func (h *ServiceHandler) RemoteSKIConnected(srv eebusapi.ServiceInterface, ski string) {
	h.knownSkisMux.Lock()
	h.connectedSkis[ski] = true
	h.knownSkisMux.Unlock()

	h.publishJSON("eebus/status", true, map[string]any{
		"connected":  true,
		"cerbo_ski":  h.localSki,
		"remote_ski": ski,
		"version":    Version,
		"timestamp":  time.Now().Format(time.RFC3339),
	})
}

func (h *ServiceHandler) RemoteSKIDisconnected(srv eebusapi.ServiceInterface, ski string) {
	h.knownSkisMux.Lock()
	delete(h.connectedSkis, ski)
	stillConnected := len(h.connectedSkis) > 0
	h.knownSkisMux.Unlock()

	h.publishJSON("eebus/status", true, map[string]any{
		"connected":  stillConnected,
		"cerbo_ski":  h.localSki,
		"remote_ski": ski,
		"version":    Version,
		"timestamp":  time.Now().Format(time.RFC3339),
	})
}

func (h *ServiceHandler) VisibleRemoteServicesUpdated(srv eebusapi.ServiceInterface, entries []shipapi.RemoteService) {
	h.knownSkisMux.Lock()
	defer h.knownSkisMux.Unlock()

	var deviceList []string
	for _, entry := range entries {
		deviceList = append(deviceList, entry.Ski)
		if !h.knownSkis[entry.Ski] {
			h.knownSkis[entry.Ski] = true
			if h.srv != nil {
				h.srv.RegisterRemoteSKI(entry.Ski)
			}
		}
	}

	h.publishJSON("eebus/discovery", false, map[string]any{
		"count":     len(entries),
		"devices":   deviceList,
		"version":   Version,
		"timestamp": time.Now().Format(time.RFC3339),
	})
}

func (h *ServiceHandler) ServicePairingDetailUpdate(ski string, detail *shipapi.ConnectionStateDetail) {}
func (h *ServiceHandler) ServiceShipIDUpdate(ski string, shipID string)                                {}

// SPINE Event Handler
func (h *ServiceHandler) HandleEvent(payload spineapi.EventPayload) {
	cerboSki := h.localSki
	if cerboSki == "" {
		cerboSki = payload.Ski
	}

	// 1. Heartbeat abfangen – auch dann, wenn spine-go payload.Data == nil sendet
	isHeartbeatFunc := payload.Function == spinemodel.FunctionTypeDeviceDiagnosisHeartbeatData ||
		payload.Function == spinemodel.FunctionTypeDeviceDiagnosisStateData

	isHeartbeatData := false
	if payload.Data != nil {
		switch payload.Data.(type) {
		case *spinemodel.DeviceDiagnosisHeartbeatDataType, *spinemodel.DeviceDiagnosisStateDataType:
			isHeartbeatData = true
		}
	}

	if isHeartbeatFunc || isHeartbeatData {
		h.publishJSON("eebus/heartbeat", false, map[string]any{
			"status":     "active",
			"cerbo_ski":  cerboSki,
			"remote_ski": payload.Ski,
			"version":    Version,
			"timestamp":  time.Now().Format(time.RFC3339),
		})
		return
	}

	if payload.Data == nil {
		return
	}

	// 2. Leistungs-Limits auswerten (§ 14a und EEG)
	if data, ok := payload.Data.(*spinemodel.LoadControlLimitListDataType); ok && data != nil {
		for _, item := range data.LoadControlLimitData {
			if item.Value == nil || item.Value.Number == nil || item.LimitId == nil {
				continue
			}

			limitActive := true
			if item.IsLimitActive != nil {
				limitActive = *item.IsLimitActive
			}

			val := float64(*item.Value.Number)
			if item.Value.Scale != nil {
				scale := int(*item.Value.Scale)
				for i := 0; i < scale; i++ {
					val *= 10
				}
				for i := 0; i > scale; i-- {
					val /= 10
				}
			}

			limitId := *item.LimitId

			if limitId == 1 {
				log.Printf("[EEBUS § 14a] Vorgabe Netzbezug empfangen: %.1f W (aktiv: %v)", val, limitActive)
				h.publishJSON("eebus/grid/limit", false, map[string]any{
					"active":        limitActive && val > 0 && val < 25000,
					"power_limit_w": val,
					"source":        "eebus",
					"version":       Version,
					"timestamp":     time.Now().Format(time.RFC3339),
				})
			} else if limitId == 2 {
				log.Printf("[EEBUS EEG] Vorgabe PV-Einspeisung empfangen: %.1f W (aktiv: %v)", val, limitActive)
				h.publishJSON("eebus/pv/limit", false, map[string]any{
					"active":        limitActive && val < 30000,
					"power_limit_w": val,
					"source":        "eebus",
					"version":       Version,
					"timestamp":     time.Now().Format(time.RFC3339),
				})
			}
		}
		return
	}
}

func (h *ServiceHandler) HandleSpineEvent(payload spineapi.EventPayload) {
	h.HandleEvent(payload)
}

func ensureCertificate(certFile, keyFile string) (tls.Certificate, error) {
	if _, err := os.Stat(certFile); err == nil {
		return tls.LoadX509KeyPair(certFile, keyFile)
	}
	tlsCert, err := shipcert.CreateCertificate(ServiceName, Manufacturer, "DE", ServiceName)
	if err != nil {
		return tls.Certificate{}, err
	}

	certOut, err := os.OpenFile(certFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := pem.Encode(certOut, &pem.Block{Type: "CERTIFICATE", Bytes: tlsCert.Certificate[0]}); err != nil {
		certOut.Close()
		return tls.Certificate{}, err
	}
	certOut.Close()

	if ecdsaKey, ok := tlsCert.PrivateKey.(*ecdsa.PrivateKey); ok {
		keyBytes, err := x509.MarshalECPrivateKey(ecdsaKey)
		if err != nil {
			return tls.Certificate{}, err
		}
		keyOut, err := os.OpenFile(keyFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if err != nil {
			return tls.Certificate{}, err
		}
		if err := pem.Encode(keyOut, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}); err != nil {
			keyOut.Close()
			return tls.Certificate{}, err
		}
		keyOut.Close()
	}
	return tlsCert, nil
}

func main() {
	showVersion := flag.Bool("version", false, "Gibt die Version aus und beendet das Programm")
	flag.Parse()
	if *showVersion {
		fmt.Printf("eebus-cerbo-linux-arm v%s\n", Version)
		os.Exit(0)
	}

	log.Printf("Starte EEBUS Service für Cerbo GX (v%s)...", Version)

	if err := os.MkdirAll(CertDir, 0755); err != nil {
		log.Fatalf("Zertifikatsordner fehlerhaft: %v", err)
	}
	certFile := filepath.Join(CertDir, "cert.crt")
	keyFile := filepath.Join(CertDir, "cert.key")

	tlsCert, err := ensureCertificate(certFile, keyFile)
	if err != nil {
		log.Fatalf("Zertifikat konnte nicht geladen/erstellt werden: %v", err)
	}

	handler := &ServiceHandler{
		knownSkis:     make(map[string]bool),
		connectedSkis: make(map[string]bool),
	}

	// EEBUS-Service zuerst konfigurieren, damit localSki bereits beim MQTT-Connect bekannt ist
	config, err := eebusapi.NewConfiguration(
		Manufacturer, Manufacturer, DeviceModel, "1000000001",
		spinemodel.DeviceTypeTypeEnergyManagementSystem,
		[]spinemodel.EntityTypeType{spinemodel.EntityTypeTypeCEM},
		4712, tlsCert, 30*time.Second,
	)
	if err != nil {
		log.Fatalf("EEBUS Konfiguration fehlerhaft: %v", err)
	}

	srv := service.NewService(config, handler)
	if err := srv.Setup(); err != nil {
		log.Fatalf("EEBUS Setup fehlgeschlagen: %v", err)
	}
	handler.srv = srv
	handler.localSki = srv.LocalService().SKI()
	log.Printf("[EEBUS] Lokale Cerbo SKI: %s (Version %s)", handler.localSki, Version)

	// MQTT mit Last Will und Reconnect-fähigem Subscribe einrichten
	lastWill := fmt.Sprintf(`{"connected":false,"reason":"service_offline","version":"%s"}`, Version)
	mqttOpts := mqtt.NewClientOptions().
		AddBroker(MqttBroker).
		SetClientID("cerbo-eebus-bridge").
		SetAutoReconnect(true).
		SetWill("eebus/status", lastWill, 0, true)

	mqttOpts.SetOnConnectHandler(func(c mqtt.Client) {
		log.Println("[MQTT] Verbunden mit Broker.")
		statusPayload, _ := json.Marshal(map[string]any{
			"connected": handler.isAnyRemoteConnected(),
			"cerbo_ski": handler.localSki,
			"version":   Version,
			"timestamp": time.Now().Format(time.RFC3339),
		})
		c.Publish("eebus/status", 0, true, statusPayload)

		c.Subscribe("eebus/service/register_ski", 0, func(client mqtt.Client, msg mqtt.Message) {
			var payload struct {
				Ski string `json:"ski"`
			}
			if err := json.Unmarshal(msg.Payload(), &payload); err == nil && payload.Ski != "" {
				log.Printf("[MQTT IN] Manueller Pairing-Befehl fuer SKI erhalten: %s", payload.Ski)

				handler.knownSkisMux.Lock()
				handler.knownSkis[payload.Ski] = true
				handler.knownSkisMux.Unlock()

				if handler.srv != nil {
					handler.srv.RegisterRemoteSKI(payload.Ski)
					log.Printf("[EEBUS] SKI %s erfolgreich fuer Pairing freigeschaltet.", payload.Ski)
				}
			} else {
				log.Printf("[MQTT ERROR] Ungueltiges Pairing-Payload: %s", string(msg.Payload()))
			}
		})
	})

	mqttClient := mqtt.NewClient(mqttOpts)
	handler.mqttClient = mqttClient
	if token := mqttClient.Connect(); token.Wait() && token.Error() != nil {
		log.Printf("[MQTT ERROR] Verbindung fehlgeschlagen: %v", token.Error())
	}

	spine.Events.Subscribe(handler)

	localEntity := srv.LocalDevice().EntityForType(spinemodel.EntityTypeTypeCEM)
	if localEntity != nil {
		f := localEntity.GetOrAddFeature(spinemodel.FeatureTypeTypeLoadControl, spinemodel.RoleTypeServer)
		f.AddFunctionType(spinemodel.FunctionTypeLoadControlLimitListData, true, true)
		f.AddFunctionType(spinemodel.FunctionTypeLoadControlLimitDescriptionListData, true, false)

		limitId1 := spinemodel.LoadControlLimitIdType(1)
		limitId2 := spinemodel.LoadControlLimitIdType(2)
		initialLimits := &spinemodel.LoadControlLimitListDataType{
			LoadControlLimitData: []spinemodel.LoadControlLimitDataType{
				{LimitId: &limitId1, Value: spinemodel.NewScaledNumberType(0)},
				{LimitId: &limitId2, Value: spinemodel.NewScaledNumberType(0)},
			},
		}
		f.SetData(spinemodel.FunctionTypeLoadControlLimitListData, initialLimits)
	}

	srv.Start()

	// Zyklischer Status- & Heartbeat-Ticker für Node-RED
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			connected := handler.isAnyRemoteConnected()
			handler.publishJSON("eebus/status", true, map[string]any{
				"connected": connected,
				"cerbo_ski": handler.localSki,
				"version":   Version,
				"timestamp": time.Now().Format(time.RFC3339),
			})
			if connected {
				handler.publishJSON("eebus/heartbeat", false, map[string]any{
					"status":    "active",
					"cerbo_ski": handler.localSki,
					"version":   Version,
					"timestamp": time.Now().Format(time.RFC3339),
				})
			}
		}
	}()

	log.Printf("[EEBUS] Service v%s lauscht auf Port 4712.", Version)

	stopChan := make(chan os.Signal, 1)
	signal.Notify(stopChan, os.Interrupt, syscall.SIGTERM)
	<-stopChan

	// Beim sauberen Beenden ebenfalls offline melden
	offlinePayload := fmt.Sprintf(`{"connected":false,"reason":"service_stopped","version":"%s"}`, Version)
	if mqttClient.IsConnected() {
		mqttClient.Publish("eebus/status", 0, true, offlinePayload).WaitTimeout(2 * time.Second)
		mqttClient.Disconnect(250)
	}
	srv.Shutdown()
}