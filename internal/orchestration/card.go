package orchestration

import (
	jsonv2 "encoding/json/v2"
	"net/http"
	"slices"
	"strings"
)

type agentCard struct {
	Name          string           `json:"name"`
	Description   string           `json:"description"`
	Version       string           `json:"version"`
	Skills        []agentSkill     `json:"skills"`
	DefaultInput  []string         `json:"defaultInputModes"`
	DefaultOutput []string         `json:"defaultOutputModes"`
	Interfaces    []agentInterface `json:"supportedInterfaces"`
	Capabilities  struct{}         `json:"capabilities"`
}

type agentSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

type agentInterface struct {
	URL     string `json:"url"`
	Binding string `json:"protocolBinding"`
	Version string `json:"protocolVersion"`
	Tenant  string `json:"tenant"`
}

func (h *filter) serveCard(w http.ResponseWriter, r *http.Request, token, agent string) {
	body, status, err := h.a2aRequest(r.Context(), "agent_card", http.MethodGet, agentPathPrefix+agent+cardSuffix, token, nil)
	if err != nil || status != http.StatusOK {
		h.writeA2A(w, r, status, err)
		return
	}
	var card agentCard
	if jsonv2.Unmarshal(body, &card) != nil || (card.Name != agent && card.Name != strings.ReplaceAll(agent, "-", "_")) {
		h.logFailure(r.Context(), "serveCard", "agent_card", classDecode, 0)
		writeStatus(w, http.StatusBadGateway)
		return
	}
	card.Name = agent
	card.Interfaces = []agentInterface{{
		URL: h.publicOrigin + agentPathPrefix + agent, Binding: "JSONRPC",
		Version: a2aVersion, Tenant: agentNamespace + "/" + agent,
	}}
	card.DefaultInput = []string{"text/plain"}
	if slices.Contains(card.DefaultOutput, "application/json") {
		card.DefaultOutput = []string{"application/json"}
	} else {
		card.DefaultOutput = []string{"text/plain"}
	}
	writeJSON(w, card)
}
