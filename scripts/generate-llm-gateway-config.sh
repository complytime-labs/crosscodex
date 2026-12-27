#!/usr/bin/env bash
# generate-llm-gateway-config.sh — Render an LLM gateway (LiteLLM or Praxis) config from template.
#
# Usage: generate-llm-gateway-config.sh <profile> <template> <dest> <ollama-host> <chat-model> <embed-model>
#   profile:     llm|llm-praxis|all (no-op for other profiles)
#   template:    Path to the gateway config template (LiteLLM or Praxis)
#   dest:        Output path for rendered config
#   ollama-host: Ollama base URL (e.g. http://localhost:11434); only LiteLLM
#                templates use it (as api_base)
#   chat-model:  Chat model name for sed substitution
#   embed-model: Embedding model name for sed substitution
#
# Panel aliases: the relationship, requires and critique panels use the gateway
# aliases panel-1..3, which must resolve to three different model families. The
# models come from a comma-separated list of exactly three names:
#   OPENAI_COMPAT_PANEL_MODELS  for the openai-compat template (default
#                               qwen4-35b-a3b,inkling-2-mini,qwen3.8-27b)
#   OLLAMA_PANEL_MODELS         for every other template (default: chat-model
#                               three times, which needs the daemon's
#                               allow_shared_panel_models; see
#                               deploy/compose.offline.yaml)
# An unset or empty variable selects the default.
#
# Critic alias: the critique stage uses the gateway alias critic, one model
# that reasons before it answers. Its model is one name:
#   OPENAI_COMPAT_CRITIC_MODEL  for the openai-compat template
#   OLLAMA_CRITIC_MODEL         for every other template
# An unset or empty variable selects the third panel model, so a setup that
# predates the alias keeps serving it with a model it already has.
#
# Thinking kwargs: the openai-compat template sends every chat alias
# chat_template_kwargs enable_thinking: false and reasoning_effort: "low" (see
# its header for why). A model whose chat template rejects that pair, or needs
# only one of them, is listed in OPENAI_COMPAT_THINKING_KWARGS as comma-separated
# <model>=<kwargs> entries, where <kwargs> is enable_thinking, reasoning_effort,
# both or none. It applies to every panel and default alias that resolves to
# that model; a model not listed gets both. The critic alias sends no thinking
# kwargs, so it reasons at its chat template's default whatever the entries
# say. Unset or empty selects the default, qwen4-35b-a3b=enable_thinking, which
# applies only while that model is in use.
set -euo pipefail

PROFILE="${1:?Usage: generate-llm-gateway-config.sh <profile> <template> <dest> <ollama-host> <chat-model> <embed-model>}"
TEMPLATE="${2:?Usage: generate-llm-gateway-config.sh <profile> <template> <dest> <ollama-host> <chat-model> <embed-model>}"
DEST="${3:?Usage: generate-llm-gateway-config.sh <profile> <template> <dest> <ollama-host> <chat-model> <embed-model>}"
OLLAMA_HOST="${4:?Usage: generate-llm-gateway-config.sh <profile> <template> <dest> <ollama-host> <chat-model> <embed-model>}"
CHAT_MODEL="${5:?Usage: generate-llm-gateway-config.sh <profile> <template> <dest> <ollama-host> <chat-model> <embed-model>}"
EMBED_MODEL="${6:?Usage: generate-llm-gateway-config.sh <profile> <template> <dest> <ollama-host> <chat-model> <embed-model>}"

# No-op for profiles that don't include an LLM gateway.
case "${PROFILE}" in
llm | llm-praxis | all) ;;
*) exit 0 ;;
esac

if [[ ! -f "${TEMPLATE}" ]]; then
	echo "ERROR: LLM gateway config template not found: ${TEMPLATE}"
	exit 1
fi

# Choose the panel list for this template and require exactly three model
# tokens (letters, digits and . - _ : /). Names reach sed and YAML unquoted, so
# anything else (spaces, quotes, ; & |) is rejected rather than escaped.
case "${TEMPLATE}" in
*openai-compat*)
	panel_var="OPENAI_COMPAT_PANEL_MODELS"
	panel_default="qwen4-35b-a3b,inkling-2-mini,qwen3.8-27b"
	thinking_default="qwen4-35b-a3b=enable_thinking"
	panel_value="${OPENAI_COMPAT_PANEL_MODELS:-${panel_default}}"
	critic_var="OPENAI_COMPAT_CRITIC_MODEL"
	critic_value="${OPENAI_COMPAT_CRITIC_MODEL:-}"
	;;
*)
	panel_var="OLLAMA_PANEL_MODELS"
	panel_default="${CHAT_MODEL},${CHAT_MODEL},${CHAT_MODEL}"
	thinking_default=""
	panel_value="${OLLAMA_PANEL_MODELS:-${panel_default}}"
	critic_var="OLLAMA_CRITIC_MODEL"
	critic_value="${OLLAMA_CRITIC_MODEL:-}"
	;;
esac
panel_token='^[A-Za-z0-9._:/-]+$'
panel_commas="${panel_value//[^,]/}"
IFS=',' read -r panel_1 panel_2 panel_3 <<<"${panel_value}"
if [[ "${#panel_commas}" -ne 2 || ! "${panel_1}" =~ ${panel_token} || ! "${panel_2}" =~ ${panel_token} || ! "${panel_3}" =~ ${panel_token} ]]; then
	echo "ERROR: ${panel_var}=${panel_value} must list exactly three model names, comma-separated (for panel-1, panel-2, panel-3)." >&2
	echo "Each name may contain only letters, digits and . - _ : / (no spaces or empty elements), e.g. ${panel_default}" >&2
	exit 1
fi
# The critic's model: one token by the same rule, defaulting to panel-3's.
critic_model="${critic_value:-${panel_3}}"
if [[ ! "${critic_model}" =~ ${panel_token} ]]; then
	echo "ERROR: ${critic_var}=${critic_value} must be one model name for the critic alias." >&2
	echo "It may contain only letters, digits and . - _ : / (no spaces or commas), e.g. ${panel_3}; unset it to use panel-3's model." >&2
	exit 1
fi

# Per-model thinking kwargs (see the header). Validated in full before anything
# is written, so a bad value never leaves a half-configured gateway behind.
thinking_var="OPENAI_COMPAT_THINKING_KWARGS"
thinking_value="${OPENAI_COMPAT_THINKING_KWARGS:-}"
thinking_usage="Use comma-separated <model>=<kwargs> entries, where <kwargs> is enable_thinking, reasoning_effort, both or none, e.g. ${thinking_var}=${CHAT_MODEL}=enable_thinking"
thinking_seen=","
if [[ -n "${thinking_value}" ]]; then
	if [[ "${TEMPLATE}" != *openai-compat* ]]; then
		echo "ERROR: ${thinking_var}=${thinking_value} is set, but this gateway config is not for an OpenAI-compatible server, so it would be ignored." >&2
		echo "Set OPENAI_COMPAT_HOST to use that server, or unset ${thinking_var}." >&2
		exit 1
	fi
	# A leading, trailing or doubled comma is an empty entry; `read -a` would drop it silently.
	if [[ "${thinking_value}" == ,* || "${thinking_value}" == *, || "${thinking_value}" == *,,* ]]; then
		echo "ERROR: ${thinking_var}=${thinking_value} has an empty entry. ${thinking_usage}" >&2
		exit 1
	fi
	IFS=',' read -r -a thinking_entries <<<"${thinking_value}"
	for thinking_entry in "${thinking_entries[@]}"; do
		if [[ ! "${thinking_entry}" =~ ^([A-Za-z0-9._:/-]+)=([a-z_]+)$ ]]; then
			echo "ERROR: ${thinking_var}=${thinking_value}: entry '${thinking_entry}' is not <model>=<kwargs>. ${thinking_usage}" >&2
			exit 1
		fi
		thinking_model="${BASH_REMATCH[1]}"
		thinking_kwargs="${BASH_REMATCH[2]}"
		case "${thinking_kwargs}" in
		enable_thinking | reasoning_effort | both | none) ;;
		*)
			echo "ERROR: ${thinking_var}=${thinking_value}: '${thinking_kwargs}' is not a known value for ${thinking_model}. ${thinking_usage}" >&2
			exit 1
			;;
		esac
		if [[ "${thinking_seen}" == *",${thinking_model},"* ]]; then
			echo "ERROR: ${thinking_var}=${thinking_value}: ${thinking_model} is listed twice. List each model once." >&2
			exit 1
		fi
		if [[ "${thinking_model}" != "${CHAT_MODEL}" && "${thinking_model}" != "${panel_1}" && "${thinking_model}" != "${panel_2}" && "${thinking_model}" != "${panel_3}" ]]; then
			echo "ERROR: ${thinking_var}=${thinking_value}: ${thinking_model} is not the chat model or a panel model (${CHAT_MODEL}; ${panel_value}), so the entry would do nothing (the critic alias sends no thinking kwargs). Fix the name or remove the entry." >&2
			exit 1
		fi
		thinking_seen="${thinking_seen}${thinking_model},"
	done
else
	# Default entries are for the default models; one whose model this config
	# does not use is skipped rather than rejected.
	IFS=',' read -r -a thinking_entries <<<"${thinking_default}"
	for thinking_entry in "${thinking_entries[@]}"; do
		thinking_model="${thinking_entry%%=*}"
		if [[ "${thinking_model}" == "${CHAT_MODEL}" || "${thinking_model}" == "${panel_1}" || "${thinking_model}" == "${panel_2}" || "${thinking_model}" == "${panel_3}" ]]; then
			thinking_value="${thinking_value:+${thinking_value},}${thinking_entry}"
		fi
	done
fi

mkdir -p "$(dirname "${DEST}")"

# OLLAMA_API_BASE is a LiteLLM template placeholder; Praxis templates use
# the fixed compose endpoint ollama:11434 and leave it unused.
# Determine the api_base LiteLLM should use to reach Ollama.
# The openai/ provider prefix requires a /v1 suffix on the base URL
# (LiteLLM's openai client appends /chat/completions, /embeddings).
# When running the local compose stack, LiteLLM reaches Ollama via
# the compose network service name. When OLLAMA_HOST is overridden
# to a remote, we use that URL directly.
if [[ "${OLLAMA_HOST}" = "http://localhost:11434" ]]; then
	# Default: use the compose-internal service name so LiteLLM
	# (a container) can reach the Ollama container on the same network.
	api_base="http://ollama:11434/v1"
else
	# Non-default: LiteLLM runs with host networking (compose.host-network.yaml),
	# so it can reach both localhost and LAN/remote hosts directly.
	api_base="${OLLAMA_HOST%/}/v1"
fi

sed \
	-e "s|OLLAMA_API_BASE|${api_base}|g" \
	-e "s|OLLAMA_CHAT_MODEL|${CHAT_MODEL}|g" \
	-e "s|OLLAMA_EMBED_MODEL|${EMBED_MODEL}|g" \
	-e "s|OLLAMA_PANEL_1_MODEL|${panel_1}|g" \
	-e "s|OLLAMA_PANEL_2_MODEL|${panel_2}|g" \
	-e "s|OLLAMA_PANEL_3_MODEL|${panel_3}|g" \
	-e "s|OLLAMA_CRITIC_ALIAS_MODEL|${critic_model}|g" \
	"${TEMPLATE}" |
	# Drop, per model, the thinking kwargs its entry leaves out. Each list item
	# names its model before its extra_body, and comment lines never match.
	awk -v entries="${thinking_value}" '
		BEGIN {
			n = split(entries, e, ",")
			for (i = 1; i <= n; i++) { eq = index(e[i], "="); kwargs[substr(e[i], 1, eq - 1)] = substr(e[i], eq + 1) }
		}
		/^  - model_name: / { send = "both" }
		/^ +model: openai\// { m = $2; sub(/^openai\//, "", m); send = (m in kwargs) ? kwargs[m] : "both" }
		/^ +enable_thinking:/ && (send == "reasoning_effort" || send == "none") { next }
		/^ +reasoning_effort:/ && (send == "enable_thinking" || send == "none") { next }
		/^ +(extra_body|chat_template_kwargs):/ && send == "none" { next }
		{ print }
	' >"${DEST}"

if grep -q OLLAMA_API_BASE "${TEMPLATE}"; then
	echo "LLM gateway config written to ${DEST}: api_base=${api_base}, chat=${CHAT_MODEL}, embed=${EMBED_MODEL}, panel=${panel_value}, critic=${critic_model}${thinking_value:+, thinking_kwargs=${thinking_value}}"
else
	echo "LLM gateway config written to ${DEST}: chat=${CHAT_MODEL}, embed=${EMBED_MODEL}, panel=${panel_value}, critic=${critic_model}"
fi
