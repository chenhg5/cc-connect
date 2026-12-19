package core

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// Language represents a supported language
type Language string

const (
	LangAuto               Language = "" // auto-detect from user messages
	LangEnglish            Language = "en"
	LangChinese            Language = "zh"
	LangTraditionalChinese Language = "zh-TW"
	LangJapanese           Language = "ja"
	LangSpanish            Language = "es"
	LangRussian            Language = "ru"
)

// I18n provides internationalized messages.
//
// All exported methods are safe to call from multiple goroutines: cc-connect
// fans out platform message handlers concurrently, all of which can call
// DetectAndSet (writes `detected`) and T / CurrentLang (read `lang`/`detected`)
// at the same time. Without the mutex `go test -race` flags real data races
// on the language fields.
type I18n struct {
	mu       sync.RWMutex
	lang     Language
	detected Language
	saveFunc func(Language) error
}

func NewI18n(lang Language) *I18n {
	return &I18n{lang: lang}
}

func (i *I18n) SetSaveFunc(fn func(Language) error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.saveFunc = fn
}

func DetectLanguage(text string) Language {
	for _, r := range text {
		if isJapanese(r) {
			return LangJapanese
		}
	}
	for _, r := range text {
		if isChinese(r) {
			return LangChinese
		}
	}
	if isRussianHint(text) {
		return LangRussian
	}
	if isSpanishHint(text) {
		return LangSpanish
	}
	return LangEnglish
}

// NormalizeLanguageString parses a configuration string (e.g. from
// opts["language"] or [projects].language) into a Language constant. The
// accepted spellings mirror the ones documented in config.example.toml:
// "en"/"english", "zh"/"chinese", "zh-TW"/"zh_TW"/"zhtw", "ja"/"japanese",
// "es"/"spanish", "ru"/"russian"/"русский", and "" / "auto" for auto-detect. Unknown values return
// LangAuto so the engine falls back to detection rather than silently
// snapping to English — operators who set language = "klingon" should see
// "auto" behaviour, not a hard English default they didn't ask for.
//
// Issue #1655 introduced this helper so the Claude Code agent (which
// receives the language via opts["language"]) can decode the string
// without duplicating the switch statement that cmd/cc-connect/main.go
// uses for engine construction.
func NormalizeLanguageString(s string) Language {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "en", "english":
		return LangEnglish
	case "zh", "chinese":
		return LangChinese
	case "zh-tw", "zh_tw", "zhtw":
		return LangTraditionalChinese
	case "ja", "japanese":
		return LangJapanese
	case "es", "spanish":
		return LangSpanish
	case "ru", "russian", "русский":
		return LangRussian
	case "", "auto":
		return LangAuto
	default:
		return LangAuto
	}
}

// Cyrillic alone cannot distinguish Russian from every related language.
// Treat the Russian alphabet as a hint, but exclude distinctive Ukrainian
// and Belarusian letters rather than claiming those messages are Russian.
func isRussianHint(text string) bool {
	found := false
	for _, r := range strings.ToLower(text) {
		if strings.ContainsRune("іїєґў", r) {
			return false
		}
		if (r >= 'а' && r <= 'я') || r == 'ё' {
			found = true
		}
	}
	return found
}

// English is the detection fallback, not positive evidence. Once Russian
// has been detected, keep it for short replies and technical input. A plain
// English sentence can still switch the automatic choice; /lang always wins.
func hasEnglishSentence(text string) bool {
	words := strings.Fields(text)
	if len(words) < 3 {
		return false
	}
	// Common command names are not evidence of conversational English.
	switch strings.ToLower(words[0]) {
	case "git", "go", "npm", "npx", "pnpm", "yarn", "make", "docker", "kubectl", "python", "python3", "node", "bash", "sh", "cc-connect", "sudo", "curl", "echo":
		return false
	}
	sentenceHint := false
	for _, word := range words {
		word = strings.Trim(word, ".,!?;:'\"")
		if word == "" {
			return false
		}
		switch strings.ToLower(word) {
		case "please", "the", "this", "that", "these", "those", "you", "your", "i", "we", "how", "what", "why", "can", "could", "would":
			sentenceHint = true
		}
		for _, r := range word {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && r != '\'' {
				return false
			}
		}
	}
	return sentenceHint
}

func isChinese(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x20000 && r <= 0x2A6DF) ||
		(r >= 0x2A700 && r <= 0x2B73F) ||
		(r >= 0x2B740 && r <= 0x2B81F) ||
		(r >= 0x2B820 && r <= 0x2CEAF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0x2F800 && r <= 0x2FA1F)
}

func isJapanese(r rune) bool {
	return (r >= 0x3040 && r <= 0x309F) || // Hiragana
		(r >= 0x30A0 && r <= 0x30FF) || // Katakana
		(r >= 0x31F0 && r <= 0x31FF) || // Katakana Phonetic Extensions
		(r >= 0xFF65 && r <= 0xFF9F) // Half-width Katakana
}

// isSpanishHint checks for characters common in Spanish but not English (ñ, ¿, ¡, accented vowels).
func isSpanishHint(text string) bool {
	for _, r := range text {
		switch r {
		case 'ñ', 'Ñ', '¿', '¡', 'á', 'é', 'í', 'ó', 'ú', 'ü':
			return true
		}
	}
	return false
}

func (i *I18n) DetectAndSet(text string) {
	i.mu.RLock()
	if i.lang != LangAuto {
		i.mu.RUnlock()
		return
	}
	currentDetected := i.detected
	i.mu.RUnlock()

	detected := DetectLanguage(text)
	if currentDetected == detected {
		return
	}

	i.mu.Lock()
	// Re-check under the write lock — another goroutine may have updated
	// i.detected between our RUnlock above and the Lock here.
	if i.lang != LangAuto || i.detected == detected ||
		(i.detected == LangRussian && detected == LangEnglish && !hasEnglishSentence(text)) {
		i.mu.Unlock()
		return
	}
	i.detected = detected
	saveFunc := i.saveFunc
	i.mu.Unlock()

	if saveFunc != nil {
		if err := saveFunc(detected); err != nil {
			fmt.Printf("failed to save language: %v\n", err)
		}
	}
}

func (i *I18n) currentLang() Language {
	// Caller holds either no lock (most public methods take RLock and call
	// this) or RLock; this helper just reads the protected fields. All
	// public methods that call currentLang() acquire i.mu.RLock first.
	if i.lang == LangAuto {
		if i.detected != "" {
			return i.detected
		}
		return LangEnglish
	}
	return i.lang
}

// CurrentLang returns the resolved language (exported for mode display).
func (i *I18n) CurrentLang() Language {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.currentLang()
}

// IsZhLike returns true for Simplified and Traditional Chinese.
func (i *I18n) IsZhLike() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	l := i.currentLang()
	return l == LangChinese || l == LangTraditionalChinese
}

// SetLang overrides the language (disabling auto-detect).
func (i *I18n) SetLang(lang Language) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.lang = lang
	i.detected = ""
}

// Message keys
type MsgKey string

const MsgImageDeliveryIncomplete MsgKey = "image_delivery_incomplete"

const (
	MsgStarting                    MsgKey = "starting"
	MsgThinking                    MsgKey = "thinking"
	MsgTool                        MsgKey = "tool"
	MsgToolResult                  MsgKey = "tool_result"
	MsgToolResultFmtStatus         MsgKey = "tool_result_fmt_status"
	MsgToolResultFmtExit           MsgKey = "tool_result_fmt_exit"
	MsgToolResultFmtNoOutput       MsgKey = "tool_result_fmt_no_output"
	MsgToolResultFmtOk             MsgKey = "tool_result_fmt_ok"
	MsgToolResultFmtFailed         MsgKey = "tool_result_fmt_failed"
	MsgExecutionStopped            MsgKey = "execution_stopped"
	MsgSessionCloseFailed          MsgKey = "session_close_failed"
	MsgSessionResumeReset          MsgKey = "session_resume_reset"
	MsgSessionResumeUnsafe         MsgKey = "session_resume_unsafe"
	MsgSessionCancelled            MsgKey = "session_cancelled"
	MsgThreadWriterConflict        MsgKey = "thread_writer_conflict"
	MsgAgentTurnReleaseReset       MsgKey = "agent_turn_release_reset"
	MsgNoExecution                 MsgKey = "no_execution"
	MsgPreviousProcessing          MsgKey = "previous_processing"
	MsgQueueFull                   MsgKey = "queue_full"
	MsgMessageQueued               MsgKey = "message_queued"
	MsgAgentIdleTimeout            MsgKey = "agent_idle_timeout"
	MsgQueuedMessageTimedOut       MsgKey = "queued_message_timed_out"
	MsgNoToolsAllowed              MsgKey = "no_tools_allowed"
	MsgCurrentTools                MsgKey = "current_tools"
	MsgCurrentSession              MsgKey = "current_session"
	MsgTurnRuntimeStatus           MsgKey = "turn_runtime_status"
	MsgTurnProcessUnknown          MsgKey = "turn_process_unknown"
	MsgTurnProcessStarting         MsgKey = "turn_process_starting"
	MsgTurnProcessAlive            MsgKey = "turn_process_alive"
	MsgTurnProcessExited           MsgKey = "turn_process_exited"
	MsgDurationMinutes             MsgKey = "duration_minutes"
	MsgDurationHoursMinutes        MsgKey = "duration_hours_minutes"
	MsgDurationDaysHoursMinutes    MsgKey = "duration_days_hours_minutes"
	MsgToolAuthNotSupported        MsgKey = "tool_auth_not_supported"
	MsgToolAllowFailed             MsgKey = "tool_allow_failed"
	MsgToolAllowedNew              MsgKey = "tool_allowed_new"
	MsgError                       MsgKey = "error"
	MsgMessageAdmissionUnavailable MsgKey = "message_admission_unavailable"
	MsgAttachmentUnavailable       MsgKey = "attachment_unavailable"
	MsgAttachmentDownloadFailed    MsgKey = "attachment_download_failed"
	MsgTelegramAttachmentTooBig    MsgKey = "telegram_attachment_too_big"
	MsgTelegramTooBigNoDetail      MsgKey = "telegram_attachment_too_big_no_detail"
	MsgCardRequesterOnly           MsgKey = "card_requester_only"
	MsgSessionNotFound             MsgKey = "session_not_found"
	MsgTargetSessionNotFound       MsgKey = "target_session_not_found"
	MsgSessionCommandsShared       MsgKey = "session_commands_shared"
	MsgSessionOwnershipUnknown     MsgKey = "session_ownership_unknown"
	MsgFailedToStartAgentSession   MsgKey = "failed_to_start_agent_session"
	MsgFailedToDeleteSession       MsgKey = "failed_to_delete_session"
	MsgEmptyResponse               MsgKey = "empty_response"
	MsgPermissionPrompt            MsgKey = "permission_prompt"
	MsgPermissionAllowed           MsgKey = "permission_allowed"
	MsgPermissionApproveAll        MsgKey = "permission_approve_all"
	MsgPermissionDenied            MsgKey = "permission_denied_msg"
	MsgPermissionHint              MsgKey = "permission_hint"
	MsgQuietOn                     MsgKey = "quiet_on"
	MsgQuietOff                    MsgKey = "quiet_off"
	MsgDisplayModeCompact          MsgKey = "display_mode_compact"
	MsgQuietGlobalOn               MsgKey = "quiet_global_on"
	MsgQuietGlobalOff              MsgKey = "quiet_global_off"
	MsgModeChanged                 MsgKey = "mode_changed"
	MsgModeNotSupported            MsgKey = "mode_not_supported"
	MsgSessionRestarting           MsgKey = "session_restarting"
	MsgSessionNotStarted           MsgKey = "session_not_started"
	MsgUntitled                    MsgKey = "untitled"
	MsgLangChanged                 MsgKey = "lang_changed"
	MsgLangInvalid                 MsgKey = "lang_invalid"
	MsgLangCurrent                 MsgKey = "lang_current"
	MsgUnknownCommand              MsgKey = "unknown_command"
	MsgWelcome                     MsgKey = "welcome"
	MsgTeamWelcomeRules            MsgKey = "team_welcome_rules"
	MsgHelp                        MsgKey = "message_help" // change from "help", which is used now for builtin command help
	MsgHelpTitle                   MsgKey = "help_title"
	MsgHelpSessionSection          MsgKey = "help_session_section"
	MsgHelpAgentSection            MsgKey = "help_agent_section"
	MsgHelpToolsSection            MsgKey = "help_tools_section"
	MsgHelpSystemSection           MsgKey = "help_system_section"
	MsgHelpTip                     MsgKey = "help_tip"
	MsgListTitle                   MsgKey = "list_title"
	MsgListTitlePaged              MsgKey = "list_title_paged"
	MsgListEmpty                   MsgKey = "list_empty"
	MsgListMore                    MsgKey = "list_more"
	MsgListPageHint                MsgKey = "list_page_hint"
	MsgListSwitchHint              MsgKey = "list_switch_hint"
	MsgListError                   MsgKey = "list_error"
	MsgHistoryEmpty                MsgKey = "history_empty"
	MsgHistoryReadFailed           MsgKey = "history_read_failed"
	MsgNameUsage                   MsgKey = "name_usage"
	MsgNameSet                     MsgKey = "name_set"
	MsgNameNoSession               MsgKey = "name_no_session"
	MsgCCSwitchAmbiguousProvider   MsgKey = "cc_switch_ambiguous_provider"
	MsgProviderNotSupported        MsgKey = "provider_not_supported"
	MsgProviderNone                MsgKey = "provider_none"
	MsgProviderCurrent             MsgKey = "provider_current"
	MsgProviderListTitle           MsgKey = "provider_list_title"
	MsgProviderListEmpty           MsgKey = "provider_list_empty"
	MsgProviderSwitchHint          MsgKey = "provider_switch_hint"
	MsgProviderNotFound            MsgKey = "provider_not_found"
	MsgProviderSwitched            MsgKey = "provider_switched"
	MsgProviderCleared             MsgKey = "provider_cleared"
	MsgProviderAdded               MsgKey = "provider_added"
	MsgProviderAddUsage            MsgKey = "provider_add_usage"
	MsgProviderAddFailed           MsgKey = "provider_add_failed"
	MsgProviderRemoved             MsgKey = "provider_removed"
	MsgProviderRemoveFailed        MsgKey = "provider_remove_failed"
	MsgCardTitleProviderAdd        MsgKey = "card_title_provider_add"
	MsgProviderAddPickHint         MsgKey = "provider_add_pick_hint"
	MsgProviderAddOther            MsgKey = "provider_add_other"
	MsgProviderAddApiKeyPrompt     MsgKey = "provider_add_api_key_prompt"
	MsgProviderAddInviteHint       MsgKey = "provider_add_invite_hint"
	MsgProviderLinkGlobal          MsgKey = "provider_link_global"
	MsgProviderLinked              MsgKey = "provider_linked"

	MsgVoiceNotEnabled               MsgKey = "voice_not_enabled"
	MsgVoiceUsingPlatformRecognition MsgKey = "voice_using_platform_recognition"
	MsgVoiceNoFFmpeg                 MsgKey = "voice_no_ffmpeg"
	MsgVoiceTranscribing             MsgKey = "voice_transcribing"
	MsgVoiceTranscribed              MsgKey = "voice_transcribed"
	MsgVoiceTranscribeFailed         MsgKey = "voice_transcribe_failed"
	MsgVoiceEmpty                    MsgKey = "voice_empty"

	MsgTTSNotEnabled MsgKey = "tts_not_enabled"
	MsgTTSStatus     MsgKey = "tts_status"
	MsgTTSSwitched   MsgKey = "tts_switched"
	MsgTTSUsage      MsgKey = "tts_usage"

	MsgHeartbeatNotAvailable MsgKey = "heartbeat_not_available"
	MsgHeartbeatStatus       MsgKey = "heartbeat_status"
	MsgHeartbeatPaused       MsgKey = "heartbeat_paused"
	MsgHeartbeatResumed      MsgKey = "heartbeat_resumed"
	MsgHeartbeatInterval     MsgKey = "heartbeat_interval"
	MsgHeartbeatTriggered    MsgKey = "heartbeat_triggered"
	MsgHeartbeatUsage        MsgKey = "heartbeat_usage"
	MsgHeartbeatInvalidMins  MsgKey = "heartbeat_invalid_mins"

	MsgCronNotAvailable       MsgKey = "cron_not_available"
	MsgCronUsage              MsgKey = "cron_usage"
	MsgCronAddUsage           MsgKey = "cron_add_usage"
	MsgCronAdded              MsgKey = "cron_added"
	MsgCronAddedExec          MsgKey = "cron_added_exec"
	MsgCronAddExecUsage       MsgKey = "cron_addexec_usage"
	MsgCronEmpty              MsgKey = "cron_empty"
	MsgCronListTitle          MsgKey = "cron_list_title"
	MsgCronListFooter         MsgKey = "cron_list_footer"
	MsgCronExecUsage          MsgKey = "cron_exec_usage"
	MsgCronTriggered          MsgKey = "cron_triggered"
	MsgCronProjectUnavailable MsgKey = "cron_project_unavailable"
	MsgCronDelUsage           MsgKey = "cron_del_usage"
	MsgCronDeleted            MsgKey = "cron_deleted"
	MsgCronNotFound           MsgKey = "cron_not_found"
	MsgCronEnabled            MsgKey = "cron_enabled"
	MsgCronDisabled           MsgKey = "cron_disabled"
	MsgCronMuted              MsgKey = "cron_muted"
	MsgCronUnmuted            MsgKey = "cron_unmuted"
	MsgCronCardHint           MsgKey = "cron_card_hint"
	MsgCronNextShort          MsgKey = "cron_next_short"
	MsgCronLastShort          MsgKey = "cron_last_short"
	MsgCronBtnEnable          MsgKey = "cron_btn_enable"
	MsgCronBtnDisable         MsgKey = "cron_btn_disable"
	MsgCronBtnMute            MsgKey = "cron_btn_mute"
	MsgCronBtnUnmute          MsgKey = "cron_btn_unmute"
	MsgCronBtnDelete          MsgKey = "cron_btn_delete"

	// Per-session model scope (model_scope = "session").
	MsgModelSessionChanged          MsgKey = "model_session_changed"
	MsgModelSessionPinNotOnProvider MsgKey = "model_session_pin_not_on_provider"
	MsgModelSessionChangeQueued     MsgKey = "model_session_change_queued"
	MsgModelSessionDefault          MsgKey = "model_session_default"
	MsgModelSessionScopeUnsupported MsgKey = "model_session_scope_unsupported"

	MsgStatusTitle                  MsgKey = "status_title"
	MsgReplyFooterRemaining         MsgKey = "reply_footer_remaining"
	MsgModelCurrent                 MsgKey = "model_current"
	MsgModelChanged                 MsgKey = "model_changed"
	MsgModelChangeFailed            MsgKey = "model_change_failed"
	MsgModelChangeQueued            MsgKey = "model_change_queued"
	MsgModelCardSwitching           MsgKey = "model_card_switching"
	MsgModelCardSwitched            MsgKey = "model_card_switched"
	MsgModelCardSwitchFailed        MsgKey = "model_card_switch_failed"
	MsgModelNotSupported            MsgKey = "model_not_supported"
	MsgModelSwitchSession           MsgKey = "model_switch_session"
	MsgModelSwitchResponse          MsgKey = "model_switch_response"
	MsgReasoningCurrent             MsgKey = "reasoning_current"
	MsgReasoningChanged             MsgKey = "reasoning_changed"
	MsgReasoningSessionChanged      MsgKey = "reasoning_session_changed"
	MsgReasoningSessionChangeQueued MsgKey = "reasoning_session_change_queued"
	MsgReasoningNotSupported        MsgKey = "reasoning_not_supported"

	MsgCompressNotSupported MsgKey = "compress_not_supported"
	MsgCompressing          MsgKey = "compressing"
	MsgCompressNoSession    MsgKey = "compress_no_session"
	MsgCompressDone         MsgKey = "compress_done"
	MsgRetryNotSupported    MsgKey = "retry_not_supported"
	MsgRetryNoSession       MsgKey = "retry_no_session"
	MsgRetryNoMessage       MsgKey = "retry_no_message"
	MsgRetryToolBlocked     MsgKey = "retry_tool_blocked"
	MsgRetryTurnMismatch    MsgKey = "retry_turn_mismatch"
	MsgRetryTurnTooLong     MsgKey = "retry_turn_too_long"
	MsgRetryFailed          MsgKey = "retry_failed"
	MsgRetryHasAttachments  MsgKey = "retry_has_attachments"
	MsgRetryResendFailed    MsgKey = "retry_resend_failed"

	MsgMemoryNotSupported MsgKey = "memory_not_supported"
	MsgMemoryShowProject  MsgKey = "memory_show_project"
	MsgMemoryShowGlobal   MsgKey = "memory_show_global"
	MsgMemoryEmpty        MsgKey = "memory_empty"
	MsgMemoryAdded        MsgKey = "memory_added"
	MsgMemoryAddFailed    MsgKey = "memory_add_failed"
	MsgMemoryAddUsage     MsgKey = "memory_add_usage"
	MsgUsageNotSupported  MsgKey = "usage_not_supported"
	MsgUsageFetchFailed   MsgKey = "usage_fetch_failed"

	// Inline strings previously hardcoded in engine.go
	MsgStatusMode             MsgKey = "status_mode"
	MsgStatusSession          MsgKey = "status_session"
	MsgStatusCron             MsgKey = "status_cron"
	MsgStatusThinkingMessages MsgKey = "status_thinking_messages"
	MsgStatusToolMessages     MsgKey = "status_tool_messages"
	MsgStatusSessionKey       MsgKey = "status_session_key"
	MsgStatusAgentSID         MsgKey = "status_agent_sid"
	MsgStatusUserID           MsgKey = "status_user_id"
	MsgStatusTaskOutcome      MsgKey = "status_task_outcome"
	MsgTaskReceived           MsgKey = "task_received"
	MsgTaskRunning            MsgKey = "task_running"
	MsgTaskWaitingApproval    MsgKey = "task_waiting_approval"
	MsgTaskCompleted          MsgKey = "task_completed"
	MsgTaskFailed             MsgKey = "task_failed"
	MsgTaskUnknown            MsgKey = "task_unknown"
	MsgDeliveryPending        MsgKey = "delivery_pending"
	MsgDeliveryDelivered      MsgKey = "delivery_delivered"
	MsgDeliveryFailed         MsgKey = "delivery_failed"
	MsgDeliveryUnknown        MsgKey = "delivery_unknown"
	MsgDeliveryNotApplicable  MsgKey = "delivery_not_applicable"
	MsgEnabledShort           MsgKey = "enabled_short"
	MsgDisabledShort          MsgKey = "disabled_short"

	MsgModelDefault               MsgKey = "model_default"
	MsgModelListTitle             MsgKey = "model_list_title"
	MsgModelUsage                 MsgKey = "model_usage"
	MsgReasoningDefault           MsgKey = "reasoning_default"
	MsgReasoningListTitle         MsgKey = "reasoning_list_title"
	MsgReasoningUsage             MsgKey = "reasoning_usage"
	MsgReasoningSelectPlaceholder MsgKey = "reasoning_select_placeholder"

	MsgModeUsage                 MsgKey = "mode_usage"
	MsgLangSelectPlaceholder     MsgKey = "lang_select_placeholder"
	MsgModelSelectPlaceholder    MsgKey = "model_select_placeholder"
	MsgModeSelectPlaceholder     MsgKey = "mode_select_placeholder"
	MsgProviderSelectPlaceholder MsgKey = "provider_select_placeholder"
	MsgProviderClearOption       MsgKey = "provider_clear_option"
	MsgCardBack                  MsgKey = "card_back"
	MsgCardPrev                  MsgKey = "card_prev"
	MsgCardNext                  MsgKey = "card_next"
	MsgCardTitleStatus           MsgKey = "card_title_status"
	MsgCardTitleLanguage         MsgKey = "card_title_language"
	MsgCardTitleModel            MsgKey = "card_title_model"
	MsgCardTitleReasoning        MsgKey = "card_title_reasoning"
	MsgCardTitleMode             MsgKey = "card_title_mode"
	MsgCardTitleSessions         MsgKey = "card_title_sessions"
	MsgCardTitleSessionsPaged    MsgKey = "card_title_sessions_paged"
	MsgCardTitleCurrentSession   MsgKey = "card_title_current_session"
	MsgCardTitleHistory          MsgKey = "card_title_history"
	MsgCardTitleHistoryLast      MsgKey = "card_title_history_last"
	MsgCardTitleProvider         MsgKey = "card_title_provider"
	MsgCardTitleCron             MsgKey = "card_title_cron"
	MsgCardTitleTimer            MsgKey = "card_title_timer"
	MsgCardTitleHeartbeat        MsgKey = "card_title_heartbeat"
	MsgCardTitleCommands         MsgKey = "card_title_commands"
	MsgCardTitleAlias            MsgKey = "card_title_alias"
	MsgCardTitleConfig           MsgKey = "card_title_config"
	MsgCardTitleSkills           MsgKey = "card_title_skills"
	MsgCardTitleDoctor           MsgKey = "card_title_doctor"
	MsgCardTitleVersion          MsgKey = "card_title_version"
	MsgCardTitleUpgrade          MsgKey = "card_title_upgrade"
	MsgListItem                  MsgKey = "list_item"
	MsgListEmptySummary          MsgKey = "list_empty_summary"
	MsgCronIDLabel               MsgKey = "cron_id_label"
	MsgCronFailedSuffix          MsgKey = "cron_failed_suffix"

	MsgTimerNotAvailable    MsgKey = "timer_not_available"
	MsgTimerUsage           MsgKey = "timer_usage"
	MsgTimerAddUsage        MsgKey = "timer_add_usage"
	MsgTimerAdded           MsgKey = "timer_added"
	MsgTimerAddedExec       MsgKey = "timer_added_exec"
	MsgTimerAddExecUsage    MsgKey = "timer_addexec_usage"
	MsgTimerEmpty           MsgKey = "timer_empty"
	MsgTimerListTitle       MsgKey = "timer_list_title"
	MsgTimerListFooter      MsgKey = "timer_list_footer"
	MsgTimerDelUsage        MsgKey = "timer_del_usage"
	MsgTimerMuteUsage       MsgKey = "timer_mute_usage"
	MsgTimerDeleted         MsgKey = "timer_deleted"
	MsgTimerNotFound        MsgKey = "timer_not_found"
	MsgTimerMuted           MsgKey = "timer_muted"
	MsgTimerUnmuted         MsgKey = "timer_unmuted"
	MsgTimerCardHint        MsgKey = "timer_card_hint"
	MsgTimerBtnMute         MsgKey = "timer_btn_mute"
	MsgTimerBtnUnmute       MsgKey = "timer_btn_unmute"
	MsgTimerBtnDelete       MsgKey = "timer_btn_delete"
	MsgTimerIDLabel         MsgKey = "timer_id_label"
	MsgTimerScheduledLabel  MsgKey = "timer_scheduled_label"
	MsgTimerFailedSuffix    MsgKey = "timer_failed_suffix"
	MsgCommandsTagAgent     MsgKey = "commands_tag_agent"
	MsgCommandsTagShell     MsgKey = "commands_tag_shell"
	MsgUpgradeTimeoutSuffix MsgKey = "upgrade_timeout_suffix"

	MsgCronScheduleLabel MsgKey = "cron_schedule_label"
	MsgCronNextRunLabel  MsgKey = "cron_next_run_label"
	MsgCronLastRunLabel  MsgKey = "cron_last_run_label"

	MsgPermBtnAllow    MsgKey = "perm_btn_allow"
	MsgPermBtnDeny     MsgKey = "perm_btn_deny"
	MsgPermBtnAllowAll MsgKey = "perm_btn_allow_all"
	MsgPermCardTitle   MsgKey = "perm_card_title"
	MsgPermCardBody    MsgKey = "perm_card_body"
	MsgPermCardNote    MsgKey = "perm_card_note"

	MsgAskQuestionTitle       MsgKey = "ask_question_title"
	MsgAskQuestionNote        MsgKey = "ask_question_note"
	MsgAskQuestionQuoteNote   MsgKey = "ask_question_quote_note"
	MsgAskQuestionNoteMulti   MsgKey = "ask_question_note_multi"
	MsgAskQuestionMulti       MsgKey = "ask_question_multi"
	MsgAskQuestionPrompt      MsgKey = "ask_question_prompt"
	MsgAskQuestionAnswered    MsgKey = "ask_question_answered"
	MsgAskQuestionStale       MsgKey = "ask_question_stale"
	MsgAskQuestionCustomInput MsgKey = "ask_question_custom_input"

	MsgCommandsTitle        MsgKey = "commands_title"
	MsgCommandsEmpty        MsgKey = "commands_empty"
	MsgCommandsHint         MsgKey = "commands_hint"
	MsgCommandsUsage        MsgKey = "commands_usage"
	MsgCommandsAddUsage     MsgKey = "commands_add_usage"
	MsgCommandsAddExecUsage MsgKey = "commands_addexec_usage"
	MsgCommandsAdded        MsgKey = "commands_added"
	MsgCommandsExecAdded    MsgKey = "commands_exec_added"
	MsgCommandsAddExists    MsgKey = "commands_add_exists"
	MsgCommandsDelUsage     MsgKey = "commands_del_usage"
	MsgCommandsDeleted      MsgKey = "commands_deleted"
	MsgCommandsNotFound     MsgKey = "commands_not_found"

	MsgCommandExecTimeout MsgKey = "command_exec_timeout"
	MsgCommandExecError   MsgKey = "command_exec_error"
	MsgCommandExecSuccess MsgKey = "command_exec_success"

	MsgSkillsTitle            MsgKey = "skills_title"
	MsgSkillsEmpty            MsgKey = "skills_empty"
	MsgSkillsHint             MsgKey = "skills_hint"
	MsgSkillsTelegramMenuHint MsgKey = "skills_telegram_menu_hint"

	MsgConfigTitle       MsgKey = "config_title"
	MsgConfigHint        MsgKey = "config_hint"
	MsgConfigGetUsage    MsgKey = "config_get_usage"
	MsgConfigSetUsage    MsgKey = "config_set_usage"
	MsgConfigUpdated     MsgKey = "config_updated"
	MsgConfigKeyNotFound MsgKey = "config_key_not_found"
	MsgConfigReloaded    MsgKey = "config_reloaded"

	MsgDaemonDoctorGuidance      MsgKey = "daemon_doctor_guidance"
	MsgDoctorEnvironmentObserved MsgKey = "doctor_environment_observed"
	MsgDoctorEnvironmentMismatch MsgKey = "doctor_environment_mismatch"
	MsgDoctorAuthUnverified      MsgKey = "doctor_auth_unverified"
	MsgDoctorPlatformUnverified  MsgKey = "doctor_platform_unverified"
	MsgDoctorRunning             MsgKey = "doctor_running"
	MsgDoctorTitle               MsgKey = "doctor_title"
	MsgDoctorSummary             MsgKey = "doctor_summary"

	MsgRestarting     MsgKey = "restarting"
	MsgRestartSuccess MsgKey = "restart_success"

	MsgUpgradeChecking    MsgKey = "upgrade_checking"
	MsgUpgradeUpToDate    MsgKey = "upgrade_up_to_date"
	MsgUpgradeAvailable   MsgKey = "upgrade_available"
	MsgUpgradeDownloading MsgKey = "upgrade_downloading"
	MsgUpgradeSuccess     MsgKey = "upgrade_success"
	MsgUpgradeDevBuild    MsgKey = "upgrade_dev_build"

	MsgWebNotSupported MsgKey = "web_not_supported"
	MsgWebNotEnabled   MsgKey = "web_not_enabled"
	MsgWebSetupSuccess MsgKey = "web_setup_success"
	MsgWebNeedRestart  MsgKey = "web_need_restart"
	MsgWebStatus       MsgKey = "web_status"

	MsgAliasEmpty      MsgKey = "alias_empty"
	MsgAliasListHeader MsgKey = "alias_list_header"
	MsgAliasAdded      MsgKey = "alias_added"
	MsgAliasDeleted    MsgKey = "alias_deleted"
	MsgAliasNotFound   MsgKey = "alias_not_found"
	MsgAliasUsage      MsgKey = "alias_usage"

	MsgNewSessionCreated              MsgKey = "new_session_created"
	MsgNewSessionCreatedName          MsgKey = "new_session_created_name"
	MsgPreviousTaskStopped            MsgKey = "previous_task_stopped"
	MsgPreviousTaskUnconfirmed        MsgKey = "previous_task_unconfirmed"
	MsgQueuedMessagesDropped          MsgKey = "queued_messages_dropped"
	MsgMessageDiscardedBySessionReset MsgKey = "message_discarded_by_session_reset"
	MsgSessionAutoResetIdle           MsgKey = "session_auto_reset_idle"
	MsgSessionClosingGraceful         MsgKey = "session_closing_graceful"

	MsgDeleteUsage              MsgKey = "delete_usage"
	MsgDeleteSuccess            MsgKey = "delete_success"
	MsgDeleteActiveDenied       MsgKey = "delete_active_denied"
	MsgDeleteNotSupported       MsgKey = "delete_not_supported"
	MsgDeleteModeTitle          MsgKey = "delete_mode_title"
	MsgDeleteModeSelect         MsgKey = "delete_mode_select"
	MsgDeleteModeSelected       MsgKey = "delete_mode_selected"
	MsgDeleteModeSelectedCount  MsgKey = "delete_mode_selected_count"
	MsgDeleteModeDeleteSelected MsgKey = "delete_mode_delete_selected"
	MsgDeleteModeCancel         MsgKey = "delete_mode_cancel"
	MsgDeleteModeConfirmTitle   MsgKey = "delete_mode_confirm_title"
	MsgDeleteModeConfirmButton  MsgKey = "delete_mode_confirm_button"
	MsgDeleteModeBackButton     MsgKey = "delete_mode_back_button"
	MsgDeleteModeEmptySelection MsgKey = "delete_mode_empty_selection"
	MsgDeleteModeResultTitle    MsgKey = "delete_mode_result_title"
	MsgDeleteModeDeletingTitle  MsgKey = "delete_mode_deleting_title"
	MsgDeleteModeDeletingBody   MsgKey = "delete_mode_deleting_body"
	MsgDeleteModeMissingSession MsgKey = "delete_mode_missing_session"

	MsgSwitchSuccess   MsgKey = "switch_success"
	MsgSwitchNoMatch   MsgKey = "switch_no_match"
	MsgSwitchNoSession MsgKey = "switch_no_session"

	MsgCommandTimeout MsgKey = "command_timeout"

	MsgBannedWordBlocked MsgKey = "banned_word_blocked"
	MsgCommandDisabled   MsgKey = "command_disabled"
	MsgAdminRequired     MsgKey = "admin_required"
	MsgCardActorRequired MsgKey = "card_actor_required"
	MsgRateLimited       MsgKey = "rate_limited"
	MsgPsSent            MsgKey = "ps_sent"
	MsgPsSendFailed      MsgKey = "ps_send_failed"
	MsgPsQueued          MsgKey = "ps_queued"
	MsgGoalUsage         MsgKey = "goal_usage"
	MsgGoalUnsupported   MsgKey = "goal_unsupported"
	MsgGoalError         MsgKey = "goal_error"
	MsgGoalCleared       MsgKey = "goal_cleared"
	MsgGoalNone          MsgKey = "goal_none"
	MsgGoalUnlimited     MsgKey = "goal_unlimited"
	MsgGoalStatus        MsgKey = "goal_status"
	MsgPsEmpty           MsgKey = "ps_empty"
	MsgPsNoSession       MsgKey = "ps_no_session"

	// Busy-steer delivery outcomes (busy_message_mode = "steer"): reported
	// from the harness prompt ACK, not from the transport write succeeding.
	MsgSteerDeliveryUnknown   MsgKey = "steer_delivery_unknown"
	MsgSteerRunInterrupted    MsgKey = "steer_run_interrupted"
	MsgSteerInputPaused       MsgKey = "steer_input_paused"
	MsgSteerQueueNotDelivered MsgKey = "steer_queue_not_delivered"
	MsgSteerWaiting           MsgKey = "steer_waiting"
	MsgSteerQueued            MsgKey = "steer_queued"
	MsgSteerStarted           MsgKey = "steer_started"
	MsgSteerHandled           MsgKey = "steer_handled"
	MsgSteerFallbackQueue     MsgKey = "steer_fallback_queue"

	// Background conversation lanes (/bg, /fg).
	MsgBgQuestionPrefix          MsgKey = "bg_question_prefix"
	MsgTurnDeadlineExceeded      MsgKey = "turn_deadline_exceeded"
	MsgFgPrevious                MsgKey = "fg_previous"
	MsgBgStartHint               MsgKey = "bg_start_hint"
	MsgBgWorkspaceHint           MsgKey = "bg_workspace_hint"
	MsgBgResumeUnavailable       MsgKey = "bg_resume_unavailable"
	MsgBgDoneHeading             MsgKey = "bg_done_heading"
	MsgBgFailedHeading           MsgKey = "bg_failed_heading"
	MsgBgInterruptedHeading      MsgKey = "bg_interrupted_heading"
	MsgBgDuration                MsgKey = "bg_duration"
	MsgBgSeconds                 MsgKey = "bg_seconds"
	MsgBgUnderSecond             MsgKey = "bg_under_second"
	MsgBgElapsed                 MsgKey = "bg_elapsed"
	MsgBgResultQuestion          MsgKey = "bg_result_question"
	MsgBgResultActions           MsgKey = "bg_result_actions"
	MsgBgInterruptedHint         MsgKey = "bg_interrupted_hint"
	MsgBgFailureEmpty            MsgKey = "bg_failure_empty"
	MsgBgForeground              MsgKey = "bg_foreground"
	MsgBgNeedsAttention          MsgKey = "bg_needs_attention"
	MsgBgRunningGroup            MsgKey = "bg_running_group"
	MsgBgWaitingInput            MsgKey = "bg_waiting_input"
	MsgBgArchive                 MsgKey = "bg_archive"
	MsgBgRecent                  MsgKey = "bg_recent"
	MsgBgHistoryTitle            MsgKey = "bg_history_title"
	MsgBgHistoryUsage            MsgKey = "bg_history_usage"
	MsgBgShowUsage               MsgKey = "bg_show_usage"
	MsgBgDeliveryUncertain       MsgKey = "bg_delivery_uncertain"
	MsgBgDeliveryFailed          MsgKey = "bg_delivery_failed"
	MsgBgActiveItem              MsgKey = "bg_active_item"
	MsgBgDisabled                MsgKey = "bg_disabled"
	MsgBgAgentNoConcurrency      MsgKey = "bg_agent_no_concurrency"
	MsgBgNoRunningTask           MsgKey = "bg_no_running_task"
	MsgBgTransferred             MsgKey = "bg_transferred"
	MsgBgQueuedRetained          MsgKey = "bg_queued_retained"
	MsgBgLimitReached            MsgKey = "bg_limit_reached"
	MsgBgUsage                   MsgKey = "bg_usage"
	MsgBgStopUsage               MsgKey = "bg_stop_usage"
	MsgBgAllowUsage              MsgKey = "bg_allow_usage"
	MsgBgListTitle               MsgKey = "bg_list_title"
	MsgBgListEmpty               MsgKey = "bg_list_empty"
	MsgBgListItem                MsgKey = "bg_list_item"
	MsgBgNotFound                MsgKey = "bg_not_found"
	MsgBgAlreadyForeground       MsgKey = "bg_already_foreground"
	MsgBgStopped                 MsgKey = "bg_stopped"
	MsgBgStopForeground          MsgKey = "bg_stop_foreground"
	MsgBgNoLiveTask              MsgKey = "bg_no_live_task"
	MsgBgNoPendingPermission     MsgKey = "bg_no_pending_permission"
	MsgBgQuestionNeedsFg         MsgKey = "bg_question_needs_fg"
	MsgBgAllowed                 MsgKey = "bg_allowed"
	MsgBgDenied                  MsgKey = "bg_denied"
	MsgFgUsage                   MsgKey = "fg_usage"
	MsgFgSwitched                MsgKey = "fg_switched"
	MsgFgQuestion                MsgKey = "fg_question"
	MsgFgResumeHint              MsgKey = "fg_resume_hint"
	MsgBgStatusRunning           MsgKey = "bg_status_running"
	MsgBgStatusWaitingPermission MsgKey = "bg_status_waiting_permission"
	MsgBgStatusCompleted         MsgKey = "bg_status_completed"
	MsgBgStatusFailed            MsgKey = "bg_status_failed"
	MsgBgStatusStopped           MsgKey = "bg_status_stopped"
	MsgBgStatusInterrupted       MsgKey = "bg_status_interrupted"
	MsgBgStatusIdle              MsgKey = "bg_status_idle"
	MsgBgUnknownQuestion         MsgKey = "bg_unknown_question"
	MsgBgContinueButton          MsgKey = "bg_continue_button"
	MsgBgDetailsButton           MsgKey = "bg_details_button"
	MsgBgResultEmpty             MsgKey = "bg_result_empty"
	MsgBgPermissionPrefix        MsgKey = "bg_permission_prefix"
	MsgBgMultiplePending         MsgKey = "bg_multiple_pending"
	MsgBgSwitchOwnedByTask       MsgKey = "bg_switch_owned_by_task"

	MsgWhoamiTitle     MsgKey = "whoami_title"
	MsgWhoamiCardTitle MsgKey = "whoami_card_title"
	MsgWhoamiName      MsgKey = "whoami_name"
	MsgWhoamiPlatform  MsgKey = "whoami_platform"
	MsgWhoamiUsage     MsgKey = "whoami_usage"

	MsgRelayNoBinding     MsgKey = "relay_no_binding"
	MsgRelayBound         MsgKey = "relay_bound"
	MsgRelayBindRemoved   MsgKey = "relay_bind_removed"
	MsgRelayBindNotFound  MsgKey = "relay_bind_not_found"
	MsgRelayBindSuccess   MsgKey = "relay_bind_success"
	MsgRelayUsage         MsgKey = "relay_usage"
	MsgRelayNotAvailable  MsgKey = "relay_not_available"
	MsgRelayUnbound       MsgKey = "relay_unbound"
	MsgRelayBindSelf      MsgKey = "relay_bind_self"
	MsgRelayNotFound      MsgKey = "relay_not_found"
	MsgRelayNoTarget      MsgKey = "relay_no_target"
	MsgRelaySetupHint     MsgKey = "relay_setup_hint"
	MsgRelaySetupOK       MsgKey = "relay_setup_ok"
	MsgRelaySetupExists   MsgKey = "relay_setup_exists"
	MsgRelaySetupNoMemory MsgKey = "relay_setup_no_memory"
	MsgRelayPartial       MsgKey = "relay_partial_response"
	MsgSetupNative        MsgKey = "setup_native"
	MsgCronSetupOK        MsgKey = "cron_setup_ok"

	MsgSearchUsage    MsgKey = "search_usage"
	MsgSearchError    MsgKey = "search_error"
	MsgSearchNoResult MsgKey = "search_no_result"
	MsgSearchResult   MsgKey = "search_result"
	MsgSearchHint     MsgKey = "search_hint"
	MsgSearchScope    MsgKey = "search_scope"
	MsgSearchMore     MsgKey = "search_more"

	MsgBuiltinCmdNew       MsgKey = "new"
	MsgBuiltinCmdList      MsgKey = "list"
	MsgBuiltinCmdSearch    MsgKey = "search"
	MsgBuiltinCmdSwitch    MsgKey = "switch"
	MsgBuiltinCmdDelete    MsgKey = "delete"
	MsgBuiltinCmdName      MsgKey = "name"
	MsgBuiltinCmdCurrent   MsgKey = "current"
	MsgBuiltinCmdHistory   MsgKey = "history"
	MsgBuiltinCmdProvider  MsgKey = "provider"
	MsgBuiltinCmdMemory    MsgKey = "memory"
	MsgBuiltinCmdAllow     MsgKey = "allow"
	MsgBuiltinCmdModel     MsgKey = "model"
	MsgBuiltinCmdReasoning MsgKey = "reasoning"
	MsgBuiltinCmdMode      MsgKey = "mode"
	MsgBuiltinCmdLang      MsgKey = "lang"
	MsgBuiltinCmdQuiet     MsgKey = "quiet"
	MsgBuiltinCmdGoal      MsgKey = "goal"
	MsgBuiltinCmdCompress  MsgKey = "compress"
	MsgBuiltinCmdRetry     MsgKey = "retry"
	MsgBuiltinCmdStop      MsgKey = "stop"
	MsgBuiltinCmdBg        MsgKey = "bg"
	MsgBuiltinCmdFg        MsgKey = "fg"
	MsgBuiltinCmdCron      MsgKey = "cron"
	MsgBuiltinCmdCommands  MsgKey = "commands"
	MsgBuiltinCmdAlias     MsgKey = "alias"
	MsgBuiltinCmdSkills    MsgKey = "skills"
	MsgBuiltinCmdConfig    MsgKey = "config"
	MsgBuiltinCmdDoctor    MsgKey = "doctor"
	MsgBuiltinCmdUpgrade   MsgKey = "upgrade"
	MsgBuiltinCmdRestart   MsgKey = "restart"
	MsgBuiltinCmdStatus    MsgKey = "status"
	MsgBuiltinCmdUsage     MsgKey = "usage"
	MsgBuiltinCmdVersion   MsgKey = "version"
	MsgBuiltinCmdHelp      MsgKey = "help"
	MsgBuiltinCmdBind      MsgKey = "bind"
	MsgBuiltinCmdShell     MsgKey = "shell"
	MsgBuiltinCmdDir       MsgKey = "dir"
	MsgBuiltinCmdDiff      MsgKey = "diff"
	MsgBuiltinCmdPs        MsgKey = "ps"

	MsgDiffEmpty       MsgKey = "diff_empty"
	MsgDiffNoDiff2HTML MsgKey = "diff_no_diff2html"

	MsgDirChanged          MsgKey = "dir_changed"
	MsgDirCurrent          MsgKey = "dir_current"
	MsgDirReset            MsgKey = "dir_reset"
	MsgDirUsage            MsgKey = "dir_usage"
	MsgDirNotSupported     MsgKey = "dir_not_supported"
	MsgDirInvalidPath      MsgKey = "dir_invalid_path"
	MsgDirHistoryTitle     MsgKey = "dir_history_title"
	MsgDirHistoryHint      MsgKey = "dir_history_hint"
	MsgDirInvalidIndex     MsgKey = "dir_invalid_index"
	MsgDirNoHistory        MsgKey = "dir_no_history"
	MsgDirNoPrevious       MsgKey = "dir_no_previous"
	MsgDirCardTitle        MsgKey = "dir_card_title"
	MsgDirCardPageHint     MsgKey = "dir_card_page_hint"
	MsgDirCardEmptyHistory MsgKey = "dir_card_empty_history"
	MsgDirCardReset        MsgKey = "dir_card_reset"
	MsgDirCardPrev         MsgKey = "dir_card_prev"
	MsgShow                MsgKey = "show"
	MsgShowUsage           MsgKey = "show_usage"
	MsgShowParseError      MsgKey = "show_parse_error"
	MsgShowNotFound        MsgKey = "show_not_found"
	MsgShowDirWithLocation MsgKey = "show_dir_with_location"
	MsgShowReadFailed      MsgKey = "show_read_failed"

	// Multi-workspace messages
	MsgWsNotEnabled             MsgKey = "ws_not_enabled"
	MsgWsNoBinding              MsgKey = "ws_no_binding"
	MsgRecoveryHint             MsgKey = "recovery_hint"
	MsgWsRecentTitle            MsgKey = "ws_recent_title"
	MsgWsRecentHint             MsgKey = "ws_recent_hint"
	MsgWsRecentExpired          MsgKey = "ws_recent_expired"
	MsgWsInfo                   MsgKey = "ws_info"
	MsgWsInfoShared             MsgKey = "ws_info_shared"
	MsgWsUsage                  MsgKey = "ws_usage"
	MsgWsInitUsage              MsgKey = "ws_init_usage"
	MsgWsBindUsage              MsgKey = "ws_bind_usage"
	MsgWsBindSuccess            MsgKey = "ws_bind_success"
	MsgWsBindNotFound           MsgKey = "ws_bind_not_found"
	MsgWsRouteUsage             MsgKey = "ws_route_usage"
	MsgWsRouteSuccess           MsgKey = "ws_route_success"
	MsgWsRouteAbsoluteRequired  MsgKey = "ws_route_absolute_required"
	MsgWsRouteNotFound          MsgKey = "ws_route_not_found"
	MsgWsRouteNotDirectory      MsgKey = "ws_route_not_directory"
	MsgWsUnbindSuccess          MsgKey = "ws_unbind_success"
	MsgWsListEmpty              MsgKey = "ws_list_empty"
	MsgWsListTitle              MsgKey = "ws_list_title"
	MsgWsSharedNoBinding        MsgKey = "ws_shared_no_binding"
	MsgWsSharedUsage            MsgKey = "ws_shared_usage"
	MsgWsSharedBindSuccess      MsgKey = "ws_shared_bind_success"
	MsgWsSharedRouteSuccess     MsgKey = "ws_shared_route_success"
	MsgWsSharedUnbindSuccess    MsgKey = "ws_shared_unbind_success"
	MsgWsSharedListEmpty        MsgKey = "ws_shared_list_empty"
	MsgWsSharedListTitle        MsgKey = "ws_shared_list_title"
	MsgWsSharedOnlyHint         MsgKey = "ws_shared_only_hint"
	MsgWsNotFoundHint           MsgKey = "ws_not_found_hint"
	MsgWsNotFoundHintGitOnly    MsgKey = "ws_not_found_hint_git_only"
	MsgWsResolutionError        MsgKey = "ws_resolution_error"
	MsgWsCloneProgress          MsgKey = "ws_clone_progress"
	MsgWsCloneSuccess           MsgKey = "ws_clone_success"
	MsgWsCloneFailed            MsgKey = "ws_clone_failed"
	MsgWsInitDirNotFound        MsgKey = "ws_init_dir_not_found"
	MsgWsInitInvalidTarget      MsgKey = "ws_init_invalid_target"
	MsgWsInitLocalPathsDisabled MsgKey = "ws_init_local_paths_disabled"
	MsgBackgroundAutoDenied     MsgKey = "background_auto_denied"
	MsgAgentVersionRequired     MsgKey = "agent_version_required"
	MsgAgentVersionUnreadable   MsgKey = "agent_version_unreadable"

	// Agent system-prompt tool sections (Issue #1655). These are appended
	// to the agent's own system prompt by core/interfaces.go AgentSystemPromptForLang
	// so that operators running cc-connect with language="zh" see the
	// send / cron / timer / relay tool documentation in their native
	// language. Translation coverage is en + zh + ru; additional
	// languages fall back to en automatically.
	MsgAgentSendToolPrompt  MsgKey = "agent_send_tool_prompt"
	MsgAgentCronToolPrompt  MsgKey = "agent_cron_tool_prompt"
	MsgAgentTimerToolPrompt MsgKey = "agent_timer_tool_prompt"
	MsgAgentRelayToolPrompt MsgKey = "agent_relay_tool_prompt"
	MsgWorkspaceInitFailed  MsgKey = "workspace_init_failed"
	MsgSwitchUsage          MsgKey = "switch_usage"
	MsgShellUsage           MsgKey = "shell_usage"
	MsgHistoryHeader        MsgKey = "history_header"
	MsgQuietUsage           MsgKey = "quiet_usage"
	MsgProviderSwitchUsage  MsgKey = "provider_switch_usage"
	MsgProviderRemoveUsage  MsgKey = "provider_remove_usage"
	MsgWhoamiUnknownUserID  MsgKey = "whoami_unknown_user_id"
	MsgWhoamiChatID         MsgKey = "whoami_chat_id"
)

const (
	MsgDoctorCLIPlatformBuild   MsgKey = "doctor_cli_platform_build"
	MsgDoctorCLIUsage           MsgKey = "doctor_cli_usage"
	MsgDoctorCLIConfig          MsgKey = "doctor_cli_config"
	MsgDoctorCLIProject         MsgKey = "doctor_cli_project"
	MsgDoctorCLIAgent           MsgKey = "doctor_cli_agent"
	MsgDoctorCLIPlatform        MsgKey = "doctor_cli_platform"
	MsgDoctorCLIConfigMismatch  MsgKey = "doctor_cli_configmismatch"
	MsgDoctorCLIPermissions     MsgKey = "doctor_cli_permissions"
	MsgDoctorCLIConnection      MsgKey = "doctor_cli_connection"
	MsgDaemonDefinitionEvidence MsgKey = "daemon_definition_evidence"
	MsgDoctorCLIDaemon          MsgKey = "doctor_cli_daemon"
	MsgDoctorCLIDelivery        MsgKey = "doctor_cli_delivery"
	MsgDoctorCLIScope           MsgKey = "doctor_cli_scope"
	MsgDoctorCLIUnverified      MsgKey = "doctor_cli_unverified"
)

var messages = map[MsgKey]map[Language]string{
	MsgImageDeliveryIncomplete: {
		LangEnglish:            "Image delivery incomplete: %d/%d confirmed. Check the failed group before retrying only the unconfirmed remainder: %v",
		LangChinese:            "图片发送未完成：已确认 %d/%d 张。请核对失败批次后，仅补发未确认的剩余图片：%v",
		LangTraditionalChinese: "圖片傳送未完成：已確認 %d/%d 張。請核對失敗批次後，僅補傳未確認的剩餘圖片：%v",
		LangJapanese:           "画像送信未完了：%d/%d 枚を確認済み。失敗したグループを確認し、未確認の画像のみ再送してください：%v",
		LangSpanish:            "Envío incompleto: %d/%d imágenes confirmadas. Comprueba el grupo fallido antes de reenviar solo las restantes sin confirmar: %v",
	},
	MsgDaemonDefinitionEvidence: {
		LangRussian:            "Параметры службы отражают настройки при установке. Фактическое окружение процесса может отличаться. Значения not_recorded могут наследоваться. От имени владельца службы отдельно проверьте работу процесса, авторизацию и доставку. Изменений нет.",
		LangEnglish:            "Service definitions record installation intent, not the active process or effective environment. not_recorded may be inherited. Check runtime, authentication and delivery separately as the service owner; nothing was modified.",
		LangChinese:            "服务定义仅记录安装意图，不代表活动进程或实际环境。not_recorded 可能来自继承。请以服务所属用户另查运行时、认证和投递；未修改任何内容。",
		LangTraditionalChinese: "服務定義僅記錄安裝意圖，不代表活動程序或實際環境。not_recorded 可能來自繼承。請以服務所屬使用者另查執行階段、認證及投遞；未修改任何內容。",
		LangJapanese:           "サービス定義はインストール時の意図であり、実行中のプロセスや実際の環境を証明しません。not_recorded は継承される可能性があります。所有者として実行状態・認証・配信を別途確認してください。変更はしていません。",
		LangSpanish:            "Las definiciones registran la intención de instalación, no el proceso activo ni su entorno efectivo. not_recorded puede heredarse. Comprueba ejecución, autenticación y entrega como propietario; no se modificó nada.",
	},
	MsgDoctorCLIPlatformBuild: {
		LangRussian:            "Настроенная платформа недоступна в этой сборке. Перед проверкой соединения установите сборку с поддержкой этой платформы.",
		LangEnglish:            "A configured platform is unavailable in this build. Install a build containing that platform before checking the connection.",
		LangChinese:            "当前构建不包含配置的平台。请先安装包含该平台的构建，再检查连接。",
		LangTraditionalChinese: "目前建置不包含設定的平台。請先安裝包含該平台的建置，再檢查連線。",
		LangJapanese:           "設定されたプラットフォームはこのビルドに含まれません。対応ビルドをインストールしてから接続を確認してください。",
		LangSpanish:            "Una plataforma configurada no está disponible en esta compilación. Instala una compilación compatible antes de verificar la conexión.",
	},
	MsgDoctorCLIUsage: {
		LangRussian:            "Используйте doctor [--config FILE] [--project NAME] [--format text|json] [--lang LANGUAGE] или doctor user-isolation.",
		LangEnglish:            "Use doctor [--config FILE] [--project NAME] [--format text|json] [--lang LANGUAGE], or doctor user-isolation.",
		LangChinese:            "用法：doctor [--config 文件] [--project 项目] [--format text|json] [--lang 语言]，或 doctor user-isolation。",
		LangTraditionalChinese: "用法：doctor [--config 檔案] [--project 專案] [--format text|json] [--lang 語言]，或 doctor user-isolation。",
		LangJapanese:           "doctor [--config FILE] [--project NAME] [--format text|json] [--lang LANGUAGE] または doctor user-isolation を使用してください。",
		LangSpanish:            "Usa doctor [--config ARCHIVO] [--project NOMBRE] [--format text|json] [--lang IDIOMA], o doctor user-isolation.",
	},
	MsgDoctorCLIConfig: {
		LangRussian:            "Не удалось прочитать или проверить конфигурацию. Проверьте права доступа и синтаксис TOML локально. Подробности скрыты для защиты учётных данных.",
		LangEnglish:            "Cannot read or validate configuration. Check file access and TOML syntax locally; parser details are withheld to protect credentials.",
		LangChinese:            "无法读取或验证配置。请在本地检查文件权限和 TOML 语法；为保护凭据，不显示解析详情。",
		LangTraditionalChinese: "無法讀取或驗證設定。請在本機檢查檔案權限和 TOML 語法；為保護憑證，不顯示解析詳情。",
		LangJapanese:           "設定を読み取りまたは検証できません。ファイル権限と TOML 構文をローカルで確認してください。認証情報保護のため詳細は表示しません。",
		LangSpanish:            "No se puede leer o validar la configuración. Revisa los permisos y la sintaxis TOML localmente; se omiten detalles para proteger credenciales.",
	},
	MsgDoctorCLIProject: {
		LangRussian:            "Проект не найден. Сверьте --project с именами проектов в конфигурации.",
		LangEnglish:            "Project not found. Check --project against configured project names.",
		LangChinese:            "未找到项目。请检查 --project 是否与配置的项目名一致。",
		LangTraditionalChinese: "找不到專案。請檢查 --project 是否與設定的專案名稱一致。",
		LangJapanese:           "プロジェクトが見つかりません。--project の名前を設定と照合してください。",
		LangSpanish:            "Proyecto no encontrado. Revisa el nombre indicado en --project.",
	},
	MsgDoctorCLIAgent: {
		LangRussian:            "Настроенный агент недоступен в этой сборке. Перед проверкой авторизации установите сборку с поддержкой этого агента.",
		LangEnglish:            "Configured agent is unavailable in this build. Install a build containing that agent before checking authentication.",
		LangChinese:            "当前构建不包含配置的 agent。请先安装包含该 agent 的构建，再验证认证。",
		LangTraditionalChinese: "目前建置不包含設定的 agent。請先安裝包含該 agent 的建置，再驗證認證。",
		LangJapanese:           "設定された agent はこのビルドに含まれません。対応ビルドをインストールしてから認証を確認してください。",
		LangSpanish:            "El agente configurado no está disponible en esta compilación. Instala una compilación compatible antes de verificar la autenticación.",
	},
	MsgDoctorCLIPlatform: {
		LangRussian:            "Платформа не настроена. Добавьте её в проект перед проверкой прав приложения.",
		LangEnglish:            "No platform configured. Add a project platform before checking its app permissions.",
		LangChinese:            "未配置平台。请先为项目添加平台，再检查应用权限。",
		LangTraditionalChinese: "未設定平台。請先為專案新增平台，再檢查應用程式權限。",
		LangJapanese:           "プラットフォームが未設定です。追加してからアプリ権限を確認してください。",
		LangSpanish:            "No hay plataforma configurada. Añade una antes de verificar los permisos de la aplicación.",
	},
	MsgDoctorCLIConfigMismatch: {
		LangRussian:            "В настройках установленной службы указан другой config.toml. Перед переустановкой проверьте --work-dir службы и --config в терминале. Отчёт ничего не меняет.",
		LangEnglish:            "Installed daemon metadata points to a different config.toml. Verify daemon --work-dir and the terminal --config before reinstalling; this report changes nothing.",
		LangChinese:            "daemon 安装元数据指向另一个 config.toml。请核对 daemon 的 --work-dir 和终端的 --config，再决定是否重装；本报告不作修改。",
		LangTraditionalChinese: "daemon 安裝中繼資料指向另一個 config.toml。請核對 daemon 的 --work-dir 和終端的 --config，再決定是否重新安裝；本報告不作修改。",
		LangJapanese:           "daemon のインストール記録は別の config.toml を参照しています。再インストール前に --work-dir と端末の --config を確認してください。変更は行いません。",
		LangSpanish:            "Los metadatos del daemon apuntan a otro config.toml. Comprueba --work-dir y --config antes de reinstalar; este informe no modifica nada.",
	},
	MsgDoctorCLIPermissions: {
		LangRussian:            "Проверьте права приложения, участие бота и доступ к получателю в консоли платформы. Наличие учётных данных не гарантирует прав доступа.",
		LangEnglish:            "Check app permissions, bot membership and recipient access in the platform console. Configured credentials do not prove permission.",
		LangChinese:            "请在平台控制台检查应用权限、机器人群成员身份和接收者访问范围。已配置凭据不能证明权限有效。",
		LangTraditionalChinese: "請在平台控制台檢查應用程式權限、機器人群組成員資格和接收者存取範圍。已設定憑證不能證明權限有效。",
		LangJapanese:           "管理画面でアプリ権限、bot の参加状態、送信先へのアクセスを確認してください。設定済みの認証情報だけでは権限を証明できません。",
		LangSpanish:            "Revisa permisos, pertenencia del bot y acceso al destinatario en la consola de la plataforma. Las credenciales configuradas no prueban los permisos.",
	},
	MsgDoctorCLIConnection: {
		LangRussian:            "Проверьте /doctor в работающем мосте и журналы подключения. Эта автономная команда не подключается к платформе.",
		LangEnglish:            "Check /doctor in the running bridge and its connection logs. This offline command does not open a platform connection.",
		LangChinese:            "请检查运行中的桥接服务的 /doctor 和连接日志。本离线命令不会连接平台。",
		LangTraditionalChinese: "請檢查執行中橋接服務的 /doctor 和連線日誌。本離線命令不會連接平台。",
		LangJapanese:           "稼働中のブリッジで /doctor と接続ログを確認してください。このオフラインコマンドは接続を開始しません。",
		LangSpanish:            "Comprueba /doctor en el puente activo y sus registros de conexión. Este comando sin conexión no abre conexiones.",
	},
	MsgDoctorCLIDaemon: {
		LangRussian:            "Выполните daemon status от имени владельца службы. Сравните конфигурацию, HOME, PATH и необходимые переменные с окружением терминала. Данные об установке не подтверждают работоспособность.",
		LangEnglish:            "Run daemon status as the service owner; compare its configuration, HOME, PATH and required environment with the terminal. Installation metadata does not prove live health.",
		LangChinese:            "请以服务所属用户运行 daemon status，并对照终端检查配置、HOME、PATH 和所需环境。安装元数据不能证明实时健康。",
		LangTraditionalChinese: "請以服務所屬使用者執行 daemon status，並對照終端檢查設定、HOME、PATH 和所需環境。安裝中繼資料不能證明即時健康。",
		LangJapanese:           "サービス所有者で daemon status を実行し、設定、HOME、PATH、必要な環境を端末と比較してください。インストール記録は稼働状態を証明しません。",
		LangSpanish:            "Ejecuta daemon status como propietario del servicio y compara configuración, HOME, PATH y entorno con la terminal. Los metadatos no prueban su estado actual.",
	},
	MsgDoctorCLIDelivery: {
		LangRussian:            "Проверьте подтверждение отправки конкретному получателю. Соединение не гарантирует доставку. Команда не отправляет сообщений.",
		LangEnglish:            "Check an actual send receipt for the intended recipient. Connection health alone does not prove delivery; this command sends no message.",
		LangChinese:            "请检查面向目标接收者的实际发送回执。连接正常不等于送达；本命令不发送消息。",
		LangTraditionalChinese: "請檢查目標接收者的實際傳送回執。連線正常不等於送達；本命令不傳送訊息。",
		LangJapanese:           "対象の送信先への実際の送信結果を確認してください。接続状態だけでは配信を証明できません。メッセージは送信しません。",
		LangSpanish:            "Comprueba un recibo real para el destinatario previsto. La conexión no prueba la entrega; este comando no envía mensajes.",
	},
	MsgDoctorCLIScope: {
		LangRussian:            "Автономная проверка в терминале. Для этапов со статусом unknown нужны данные работающего процесса. Код 1 — нарушено обязательное условие, 2 — проверка неполная.",
		LangEnglish:            "Offline terminal preflight. Unknown stages require runtime evidence. Exit 1: failed prerequisite; exit 2: incomplete verification.",
		LangChinese:            "终端离线预检。unknown 环节需要运行时证据。退出 1：前置检查失败；退出 2：验证不完整。",
		LangTraditionalChinese: "終端離線預檢。unknown 環節需要執行階段證據。退出 1：前置檢查失敗；退出 2：驗證不完整。",
		LangJapanese:           "端末のオフライン事前確認です。unknown には実行時の証拠が必要です。終了 1：前提条件失敗、終了 2：検証未完了。",
		LangSpanish:            "Comprobación previa sin conexión desde la terminal. Unknown requiere evidencia en ejecución. Salida 1: requisito fallido; salida 2: verificación incompleta.",
	},
	MsgDoctorCLIUnverified: {
		LangRussian:            "Не проверено. Нет данных работающего процесса.",
		LangEnglish:            "Not verified: no live runtime evidence collected.",
		LangChinese:            "未验证：未采集实时运行证据。",
		LangTraditionalChinese: "未驗證：未收集即時執行證據。",
		LangJapanese:           "未確認：実行時の証拠は収集されていません。",
		LangSpanish:            "Sin verificar: no se recopilaron pruebas en ejecución.",
	},

	MsgTurnRuntimeStatus: {
		LangRussian:            "Запрос выполняется (блокировка удерживается %s). Процесс агента: %s. Сообщений в очереди: %d",
		LangEnglish:            "Current turn: running (lock held %s); agent process: %s; queued messages: %d",
		LangChinese:            "当前轮次：运行中（持锁 %s）；Agent 进程：%s；排队消息：%d",
		LangTraditionalChinese: "目前回合：執行中（鎖定 %s）；Agent 行程：%s；佇列訊息：%d",
		LangJapanese:           "現在のターン：実行中（ロック %s）；Agent プロセス：%s；待機メッセージ：%d",
		LangSpanish:            "Turno actual: en curso (bloqueo %s); proceso del agente: %s; mensajes en cola: %d",
	},
	MsgTurnProcessUnknown: {
		LangRussian: "неизвестно",
		LangEnglish: "unknown", LangChinese: "未知", LangTraditionalChinese: "不明", LangJapanese: "不明", LangSpanish: "desconocido",
	},
	MsgTurnProcessStarting: {
		LangRussian: "запускается",
		LangEnglish: "starting", LangChinese: "启动中", LangTraditionalChinese: "啟動中", LangJapanese: "起動中", LangSpanish: "iniciando",
	},
	MsgTurnProcessAlive: {
		LangRussian: "работает",
		LangEnglish: "alive", LangChinese: "存活", LangTraditionalChinese: "運作中", LangJapanese: "稼働中", LangSpanish: "activo",
	},
	MsgTurnProcessExited: {
		LangRussian: "завершён",
		LangEnglish: "exited", LangChinese: "已退出", LangTraditionalChinese: "已結束", LangJapanese: "終了", LangSpanish: "terminado",
	},
	MsgDurationMinutes: {
		LangRussian: "%d мин",
		LangEnglish: "%dm", LangChinese: "%d分钟", LangTraditionalChinese: "%d分鐘", LangJapanese: "%d分", LangSpanish: "%dm",
	},
	MsgDurationHoursMinutes: {
		LangRussian: "%d ч %d мин",
		LangEnglish: "%dh %dm", LangChinese: "%d小时 %d分钟", LangTraditionalChinese: "%d小時 %d分鐘", LangJapanese: "%d時間 %d分", LangSpanish: "%dh %dm",
	},
	MsgDurationDaysHoursMinutes: {
		LangRussian: "%d д %d ч %d мин",
		LangEnglish: "%dd %dh %dm", LangChinese: "%d天 %d小时 %d分钟", LangTraditionalChinese: "%d天 %d小時 %d分鐘", LangJapanese: "%d日 %d時間 %d分", LangSpanish: "%d días %dh %dm",
	},
	MsgAgentVersionRequired: {
		LangEnglish:            "%s requires %s %s or newer (stable). Upgrade with `%s`; custom command wrappers must forward `--version` and return the plain CLI version.",
		LangChinese:            "%s 需要 %s %s 或更高的稳定版本。请运行 `%s` 升级；自定义命令包装器必须透传 `--version` 并返回纯 CLI 版本号。",
		LangTraditionalChinese: "%s 需要 %s %s 或更新的穩定版本。請執行 `%s` 升級；自訂命令包裝器必須轉送 `--version` 並回傳純 CLI 版本號。",
		LangJapanese:           "%s には %s %s 以降の安定版が必要です。`%s` で更新してください。カスタムコマンドのラッパーは `--version` を転送し、CLI のバージョン番号のみを返す必要があります。",
		LangSpanish:            "%s requiere %s %s o una versión estable posterior. Actualice con `%s`; los comandos envoltorios deben reenviar `--version` y devolver solo la versión de la CLI.",
	},
	MsgAgentVersionUnreadable: {
		LangEnglish:            "%s could not read the %s version: `--version` did not print a plain version number such as 1.2.3. Version %s or newer (stable) is required; custom command wrappers must forward `--version` unchanged. Install or upgrade with `%s`.",
		LangChinese:            "%s 无法读取 %s 的版本号：`--version` 未返回类似 1.2.3 的纯版本号。需要 %s 或更高的稳定版本；自定义命令包装器必须原样透传 `--version`。请运行 `%s` 安装或升级。",
		LangTraditionalChinese: "%s 無法讀取 %s 的版本號：`--version` 未回傳類似 1.2.3 的純版本號。需要 %s 或更新的穩定版本；自訂命令包裝器必須原樣轉送 `--version`。請執行 `%s` 安裝或升級。",
		LangJapanese:           "%s は %s のバージョンを判別できませんでした。`--version` が 1.2.3 のような単純なバージョン番号を返しませんでした。%s 以降の安定版が必要です。カスタムコマンドのラッパーは `--version` をそのまま転送する必要があります。`%s` でインストールまたは更新してください。",
		LangSpanish:            "%s no pudo leer la versión de %s: `--version` no devolvió un número de versión simple como 1.2.3. Se requiere la versión %s o una posterior estable; los comandos envoltorios deben reenviar `--version` sin cambios. Instale o actualice con `%s`.",
	},
	MsgStarting: {
		LangRussian:            "⏳ Обрабатываю...",
		LangEnglish:            "⏳ Processing...",
		LangChinese:            "⏳ 处理中...",
		LangTraditionalChinese: "⏳ 處理中...",
		LangJapanese:           "⏳ 処理中...",
		LangSpanish:            "⏳ Procesando...",
	},
	MsgThinking: {
		LangRussian: "💭 %s",
		LangEnglish: "💭 %s",
		LangChinese: "💭 %s",
	},
	MsgTool: {
		LangRussian:            "🔧 **Инструмент №%d: %s**\n---\n%s",
		LangEnglish:            "🔧 **Tool #%d: %s**\n---\n%s",
		LangChinese:            "🔧 **工具 #%d: %s**\n---\n%s",
		LangTraditionalChinese: "🔧 **工具 #%d: %s**\n---\n%s",
		LangJapanese:           "🔧 **ツール #%d: %s**\n---\n%s",
		LangSpanish:            "🔧 **Herramienta #%d: %s**\n---\n%s",
	},
	MsgToolResult: {
		LangRussian:            "📤 **%s**\n---\n%s",
		LangEnglish:            "📤 **%s**\n---\n%s",
		LangChinese:            "📤 **%s**\n---\n%s",
		LangTraditionalChinese: "📤 **%s**\n---\n%s",
		LangJapanese:           "📤 **%s**\n---\n%s",
		LangSpanish:            "📤 **%s**\n---\n%s",
	},
	MsgToolResultFmtStatus: {
		LangRussian:            "Статус",
		LangEnglish:            "Status",
		LangChinese:            "状态",
		LangTraditionalChinese: "狀態",
		LangJapanese:           "ステータス",
		LangSpanish:            "Estado",
	},
	MsgToolResultFmtExit: {
		LangRussian:            "Код выхода",
		LangEnglish:            "Exit",
		LangChinese:            "退出码",
		LangTraditionalChinese: "結束代碼",
		LangJapanese:           "終了コード",
		LangSpanish:            "Salida",
	},
	MsgToolResultFmtNoOutput: {
		LangRussian:            "Нет вывода",
		LangEnglish:            "No output",
		LangChinese:            "无输出",
		LangTraditionalChinese: "無輸出",
		LangJapanese:           "出力なし",
		LangSpanish:            "Sin salida",
	},
	MsgToolResultFmtOk: {
		LangRussian:            "успешно",
		LangEnglish:            "ok",
		LangChinese:            "ok",
		LangTraditionalChinese: "ok",
		LangJapanese:           "ok",
		LangSpanish:            "ok",
	},
	MsgToolResultFmtFailed: {
		LangRussian:            "ошибка",
		LangEnglish:            "failed",
		LangChinese:            "failed",
		LangTraditionalChinese: "failed",
		LangJapanese:           "failed",
		LangSpanish:            "fallido",
	},
	MsgExecutionStopped: {
		LangRussian:            "⏹ Выполнение остановлено.",
		LangEnglish:            "⏹ Execution stopped.",
		LangChinese:            "⏹ 执行已停止。",
		LangTraditionalChinese: "⏹ 執行已停止。",
		LangJapanese:           "⏹ 実行を停止しました。",
		LangSpanish:            "⏹ Ejecución detenida.",
	},
	MsgSessionCloseFailed: {
		LangRussian:            "⚠️ Внимание: не удалось подтвердить завершение фонового процесса остановленной сессии. Он может продолжать работу со старыми учётными данными.",
		LangEnglish:            "⚠️ Warning: the stopped session's background process could not be confirmed killed. It may still be running and using its old credentials.",
		LangChinese:            "⚠️ 警告：已停止会话的后台进程未能确认已终止，可能仍在运行并占用原有凭证。",
		LangTraditionalChinese: "⚠️ 警告：已停止會話的後台進程未能確認已終止，可能仍在運行並佔用原有憑證。",
		LangJapanese:           "⚠️ 警告：停止したセッションのバックグラウンドプロセスの終了を確認できませんでした。まだ実行中で、以前の認証情報を使用している可能性があります。",
		LangSpanish:            "⚠️ Advertencia: no se pudo confirmar que el proceso en segundo plano de la sesión detenida haya finalizado. Podría seguir en ejecución usando sus credenciales anteriores.",
	},
	MsgSessionResumeReset: {
		LangEnglish:            "⚠️ Could not resume the previous session. Retrying once without its context.",
		LangChinese:            "⚠️ 旧会话恢复失败，上下文已重置。正在用新会话重试一次。",
		LangTraditionalChinese: "⚠️ 舊會話恢復失敗，已重設上下文。正在用新會話重試一次。",
		LangJapanese:           "⚠️ 前のセッションを再開できませんでした。以前の文脈を引き継がずに一度だけ再試行します。",
		LangSpanish:            "⚠️ No se pudo reanudar la sesión anterior. Se hará un único reintento sin el contexto anterior.",
	},
	MsgSessionResumeUnsafe: {
		LangRussian:            "⚠️ Не удалось подтвердить остановку предыдущего процесса, поэтому эта беседа НЕ возобновлена — вместо неё создана новая сессия (без прежнего контекста). Это предотвращает одновременную работу двух агентов с одной беседой.",
		LangEnglish:            "⚠️ The previous process could not be confirmed stopped, so this conversation was NOT resumed — a brand-new session was started instead (earlier context is not carried over). This avoids two agents acting on the same conversation.",
		LangChinese:            "⚠️ 上一个进程未能确认已停止，因此没有续接原会话，已为你开启全新会话（此前上下文未带入）。这是为了避免两个智能体同时操作同一个会话。",
		LangTraditionalChinese: "⚠️ 上一個行程未能確認已停止，因此沒有續接原會話，已為你開啟全新會話（先前上下文未帶入）。這是為了避免兩個智能體同時操作同一個會話。",
		LangJapanese:           "⚠️ 前のプロセスの停止を確認できなかったため、会話を再開せず新しいセッションを開始しました（以前の文脈は引き継がれません）。同じ会話を2つのエージェントが操作するのを防ぐためです。",
		LangSpanish:            "⚠️ No se pudo confirmar que el proceso anterior se detuviera, así que no se reanudó esta conversación: se inició una sesión nueva (sin el contexto anterior). Así se evita que dos agentes actúen sobre la misma conversación.",
	},
	MsgSessionCancelled: {
		LangRussian:            "Сессия отменена. Можно отправлять новые инструкции.",
		LangEnglish:            "Session cancelled. Ready for new instructions.",
		LangChinese:            "会话已取消。可以继续新的对话。",
		LangTraditionalChinese: "會話已取消。可以繼續新的對話。",
		LangJapanese:           "セッションをキャンセルしました。新しい指示を受け付けます。",
		LangSpanish:            "Sesion cancelada. Listo para nuevas instrucciones.",
	},
	MsgNoExecution: {
		LangRussian:            "Сейчас ничего не выполняется.",
		LangEnglish:            "No execution in progress.",
		LangChinese:            "没有正在执行的任务。",
		LangTraditionalChinese: "沒有正在執行的任務。",
		LangJapanese:           "実行中のタスクはありません。",
		LangSpanish:            "No hay ejecución en progreso.",
	},
	MsgPreviousProcessing: {
		LangRussian:            "⏳ Предыдущий запрос ещё обрабатывается. Используйте `/ps <message>`, чтобы дополнить текущую задачу.",
		LangEnglish:            "⏳ Previous request still processing. Use `/ps <message>` to send a P.S. to the running task.",
		LangChinese:            "⏳ 上一个请求仍在处理中。使用 `/ps <消息>` 可向正在执行的任务追加补充信息。",
		LangTraditionalChinese: "⏳ 上一個請求仍在處理中。使用 `/ps <訊息>` 可向正在執行的任務追加補充資訊。",
		LangJapanese:           "⏳ 前のリクエストを処理中です。`/ps <メッセージ>` で実行中のタスクに補足情報を送れます。",
		LangSpanish:            "⏳ La solicitud anterior aún se está procesando. Use `/ps <mensaje>` para enviar un P.S. a la tarea en curso.",
	},
	MsgMessageQueued: {
		LangRussian:            "📬 Сообщение получено — обработаю его после завершения текущей задачи.",
		LangEnglish:            "📬 Message received — will process after the current task finishes.",
		LangChinese:            "📬 消息已收到，将在当前任务完成后处理。",
		LangTraditionalChinese: "📬 訊息已收到，將在目前任務完成後處理。",
		LangJapanese:           "📬 メッセージを受信しました。現在のタスク完了後に処理します。",
		LangSpanish:            "📬 Mensaje recibido — se procesará después de que termine la tarea actual.",
	},
	MsgAgentIdleTimeout: {
		LangRussian:            "⏳ Время ожидания истекло после %s бездействия. История сохранена. Отправьте ещё одно сообщение, чтобы продолжить.",
		LangEnglish:            "⏳ This run timed out after %s without new activity. Conversation history was preserved; send another message to continue.",
		LangChinese:            "⏳ 本轮运行连续 %s 没有新活动，已超时终止。会话历史仍然保留，发送下一条消息即可继续。",
		LangTraditionalChinese: "⏳ 本輪執行連續 %s 沒有新活動，已逾時終止。對話歷史仍然保留，傳送下一則訊息即可繼續。",
		LangJapanese:           "⏳ この実行は %s の間新しい動きがなかったためタイムアウトしました。会話履歴は保持されています。次のメッセージを送信すると続行できます。",
		LangSpanish:            "⏳ Esta ejecución agotó el tiempo tras %s sin actividad nueva. El historial de la conversación se conservó; envía otro mensaje para continuar.",
	},
	MsgQueuedMessageTimedOut: {
		LangRussian:            "⚠️ Сообщение из очереди не обработано из-за тайм-аута предыдущего запуска. История сохранена. Отправьте сообщение ещё раз.",
		LangEnglish:            "⚠️ This queued message was not processed because the previous run timed out. Conversation history was preserved; please send this message again.",
		LangChinese:            "⚠️ 上一轮运行超时，这条排队消息未被处理。会话历史仍然保留，请重新发送这条消息。",
		LangTraditionalChinese: "⚠️ 上一輪執行逾時，這則排隊訊息未被處理。對話歷史仍然保留，請重新傳送這則訊息。",
		LangJapanese:           "⚠️ 前の実行がタイムアウトしたため、この待機中のメッセージは処理されませんでした。会話履歴は保持されています。このメッセージをもう一度送信してください。",
		LangSpanish:            "⚠️ Este mensaje en cola no se procesó porque la ejecución anterior agotó el tiempo. El historial de la conversación se conservó; vuelve a enviar este mensaje.",
	},
	MsgQueueFull: {
		LangRussian:            "📬 Очередь сообщений заполнена (ожидают: %d). Дождитесь завершения текущих задач.",
		LangEnglish:            "📬 Message queue is full (%d pending). Please wait for current tasks to complete.",
		LangChinese:            "📬 消息队列已满（%d 条待处理）。请等待当前任务完成。",
		LangTraditionalChinese: "📬 訊息佇列已滿（%d 則待處理）。請等待目前任務完成。",
		LangJapanese:           "📬 メッセージキューが満杯です（%d 件待ち）。現在のタスク完了をお待ちください。",
		LangSpanish:            "📬 La cola de mensajes está llena (%d pendientes). Espere a que las tareas actuales se completen.",
	},
	MsgNoToolsAllowed: {
		LangRussian:            "Нет заранее разрешённых инструментов.\nИспользование: `/allow <tool_name>`\nПример: `/allow Bash`",
		LangEnglish:            "No tools pre-allowed.\nUsage: `/allow <tool_name>`\nExample: `/allow Bash`",
		LangChinese:            "尚未预授权任何工具。\n用法: `/allow <工具名>`\n示例: `/allow Bash`",
		LangTraditionalChinese: "尚未預授權任何工具。\n用法: `/allow <工具名>`\n範例: `/allow Bash`",
		LangJapanese:           "事前許可されたツールはありません。\n使い方: `/allow <ツール名>`\n例: `/allow Bash`",
		LangSpanish:            "No hay herramientas pre-autorizadas.\nUso: `/allow <nombre_herramienta>`\nEjemplo: `/allow Bash`",
	},
	MsgCurrentTools: {
		LangRussian:            "Заранее разрешённые инструменты: %s",
		LangEnglish:            "Pre-allowed tools: %s",
		LangChinese:            "预授权的工具: %s",
		LangTraditionalChinese: "預授權的工具: %s",
		LangJapanese:           "事前許可済みツール: %s",
		LangSpanish:            "Herramientas pre-autorizadas: %s",
	},
	MsgCurrentSession: {
		LangRussian:            "📌 Текущая сессия\nНазвание: %s\nID сессии: %s\nЛокальных сообщений: %d",
		LangEnglish:            "📌 Current session\nName: %s\nSession ID: %s\nLocal messages: %d",
		LangChinese:            "📌 当前会话\n名称: %s\n会话 ID: %s\n本地消息数: %d",
		LangTraditionalChinese: "📌 目前工作階段\n名稱: %s\n工作階段 ID: %s\n本機訊息數: %d",
		LangJapanese:           "📌 現在のセッション\n名前: %s\nセッション ID: %s\nローカルメッセージ数: %d",
		LangSpanish:            "📌 Sesión actual\nNombre: %s\nID de sesión: %s\nMensajes locales: %d",
	},
	MsgToolAuthNotSupported: {
		LangRussian:            "Этот агент не поддерживает управление разрешениями инструментов.",
		LangEnglish:            "This agent does not support tool authorization.",
		LangChinese:            "此代理不支持工具授权。",
		LangTraditionalChinese: "此代理不支援工具授權。",
		LangJapanese:           "このエージェントはツール認可をサポートしていません。",
		LangSpanish:            "Este agente no soporta la autorización de herramientas.",
	},
	MsgToolAllowFailed: {
		LangRussian:            "Не удалось разрешить инструмент: %v",
		LangEnglish:            "Failed to allow tool: %v",
		LangChinese:            "授权工具失败: %v",
		LangTraditionalChinese: "授權工具失敗: %v",
		LangJapanese:           "ツール許可に失敗しました: %v",
		LangSpanish:            "Error al autorizar herramienta: %v",
	},
	MsgToolAllowedNew: {
		LangRussian:            "✅ Инструмент `%s` заранее разрешён. Настройка вступит в силу в следующей сессии.",
		LangEnglish:            "✅ Tool `%s` pre-allowed. Takes effect on next session.",
		LangChinese:            "✅ 工具 `%s` 已预授权。将在下次会话生效。",
		LangTraditionalChinese: "✅ 工具 `%s` 已預授權。將在下次會話生效。",
		LangJapanese:           "✅ ツール `%s` を事前許可しました。次のセッションから有効になります。",
		LangSpanish:            "✅ Herramienta `%s` pre-autorizada. Se aplicará en la próxima sesión.",
	},
	MsgCardRequesterOnly: {
		LangRussian:            "Управлять карточкой может только автор запроса",
		LangEnglish:            "Only the requester can operate this card",
		LangChinese:            "此卡片仅提问者本人可操作",
		LangTraditionalChinese: "此卡片僅提問者本人可操作",
		LangJapanese:           "このカードは質問者本人のみ操作できます",
		LangSpanish:            "Solo quien hizo la solicitud puede usar esta tarjeta",
	},
	MsgAttachmentUnavailable: {
		LangRussian:            "Вложение недоступно: %s. Оно отправлено, но прочитать его не удалось.",
		LangEnglish:            "Attachment unavailable: %s. The attachment was sent but could not be read.",
		LangChinese:            "附件无法读取：%s。消息确实带有附件，但本次未能取得文件内容。",
		LangTraditionalChinese: "附件無法讀取：%s。訊息確實帶有附件，但本次未能取得檔案內容。",
		LangJapanese:           "添付ファイルを読み取れません：%s。添付ファイルは送信されましたが、内容を取得できませんでした。",
		LangSpanish:            "Archivo adjunto no disponible: %s. Se envió el archivo, pero no se pudo leer su contenido.",
	},
	MsgAttachmentDownloadFailed: {
		LangRussian:            "⚠️ Не удалось скачать вложение. Отправьте его ещё раз.",
		LangEnglish:            "⚠️ Attachment download failed. Please send it again.",
		LangChinese:            "⚠️ 附件下载失败，请重新发送。",
		LangTraditionalChinese: "⚠️ 附件下載失敗，請重新傳送。",
		LangJapanese:           "⚠️ 添付ファイルのダウンロードに失敗しました。再送してください。",
		LangSpanish:            "⚠️ No se pudo descargar el archivo adjunto. Vuelve a enviarlo.",
	},
	MsgTelegramAttachmentTooBig: {
		LangRussian:            "⚠️ Не удалось скачать файл: превышен лимит Telegram для ботов в 20 МБ (%s). Сожмите файл или разделите его на части и отправьте ещё раз.",
		LangEnglish:            "⚠️ The file is larger than the 20 MB limit for Telegram bots and could not be downloaded: %s. Please compress it or split it into smaller parts and send it again.",
		LangChinese:            "⚠️ 文件超过 Telegram 机器人 20 MB 的接收上限，无法下载：%s。请压缩或分卷后重新发送。",
		LangTraditionalChinese: "⚠️ 檔案超過 Telegram 機器人 20 MB 的接收上限，無法下載：%s。請壓縮或分卷後重新傳送。",
		LangJapanese:           "⚠️ ファイルが Telegram ボットの受信上限（20 MB）を超えているため、ダウンロードできません：%s。圧縮または分割して再送してください。",
		LangSpanish:            "⚠️ El archivo supera el límite de 20 MB de los bots de Telegram y no se pudo descargar: %s. Comprímelo o divídelo en partes más pequeñas y vuelve a enviarlo.",
	},
	MsgTelegramTooBigNoDetail: {
		LangRussian:            "⚠️ Не удалось скачать файл: превышен лимит Telegram для ботов в 20 МБ. Сожмите файл или разделите его на части и отправьте ещё раз.",
		LangEnglish:            "⚠️ The file is larger than the 20 MB limit for Telegram bots and could not be downloaded. Please compress it or split it into smaller parts and send it again.",
		LangChinese:            "⚠️ 文件超过 Telegram 机器人 20 MB 的接收上限，无法下载。请压缩或分卷后重新发送。",
		LangTraditionalChinese: "⚠️ 檔案超過 Telegram 機器人 20 MB 的接收上限，無法下載。請壓縮或分卷後重新傳送。",
		LangJapanese:           "⚠️ ファイルが Telegram ボットの受信上限（20 MB）を超えているため、ダウンロードできません。圧縮または分割して再送してください。",
		LangSpanish:            "⚠️ El archivo supera el límite de 20 MB de los bots de Telegram y no se pudo descargar. Comprímelo o divídelo en partes más pequeñas y vuelve a enviarlo.",
	},
	MsgError: {
		LangRussian:            "❌ Ошибка: %v",
		LangEnglish:            "❌ Error: %v",
		LangChinese:            "❌ 错误: %v",
		LangTraditionalChinese: "❌ 錯誤: %v",
		LangJapanese:           "❌ エラー: %v",
		LangSpanish:            "❌ Error: %v",
	},
	MsgMessageAdmissionUnavailable: {
		LangRussian:            "⚠️ Не удалось надёжно сохранить сообщение. Перед отправкой нового сообщения проверьте /status.",
		LangEnglish:            "⚠️ I could not safely record this message. Check /status before sending a new message.",
		LangChinese:            "⚠️ 无法安全记录这条消息。发送新消息前请先用 /status 核对。",
		LangTraditionalChinese: "⚠️ 無法安全記錄這則訊息。傳送新訊息前請先用 /status 核對。",
		LangJapanese:           "⚠️ このメッセージを安全に記録できませんでした。新しいメッセージを送る前に /status で確認してください。",
		LangSpanish:            "⚠️ No pude registrar este mensaje de forma segura. Consulta /status antes de enviar uno nuevo.",
	},
	MsgBackgroundAutoDenied: {
		LangRussian:            "⚠️ Фоновая задача запросила разрешение для `%s`, но получила автоматический отказ (нет активного запроса пользователя). Отправьте сообщение или используйте `/yolo`, чтобы разрешать последующие запросы.",
		LangEnglish:            "⚠️ Background task requested permission for `%s` but was auto-denied (no active user turn). Send a message or use `/yolo` to approve future requests.",
		LangChinese:            "⚠️ 后台任务请求使用工具 `%s` 的权限，但已自动拒绝（当前无活跃会话）。请发送消息或使用 `/yolo` 授权后续请求。",
		LangTraditionalChinese: "⚠️ 後台任務請求使用工具 `%s` 的權限，但已自動拒絕（目前無活躍會話）。請發送訊息或使用 `/yolo` 授權後續請求。",
		LangJapanese:           "⚠️ バックグラウンドタスクがツール `%s` の権限を要求しましたが、自動的に拒否されました（アクティブなユーザーターンなし）。メッセージを送信するか `/yolo` を使用して今後のリクエストを承認してください。",
		LangSpanish:            "⚠️ Una tarea en segundo plano solicitó permiso para `%s` pero se denegó automáticamente (sin turno de usuario activo). Envía un mensaje o usa `/yolo` para aprobar solicitudes futuras.",
	},
	MsgSessionCommandsShared: {
		LangRussian:            "Управление сессиями недоступно в общих чатах. Управляйте своими сессиями в личном чате.",
		LangEnglish:            "Session management is unavailable in shared conversations. Use a private chat to manage your own sessions.",
		LangChinese:            "共享会话中无法管理个人会话。请在私聊中管理自己的会话。",
		LangTraditionalChinese: "共享會話中無法管理個人會話。請在私聊中管理自己的會話。",
		LangJapanese:           "共有会話では個人のセッションを管理できません。個別チャットで管理してください。",
		LangSpanish:            "No se pueden gestionar sesiones personales en conversaciones compartidas. Usa un chat privado para gestionar tus sesiones.",
	},
	MsgSessionOwnershipUnknown: {
		LangRussian:            "Не удалось подтвердить владельца сессии. Начните личную сессию командой /new.",
		LangEnglish:            "This session's ownership cannot be verified. Use /new to start a private session.",
		LangChinese:            "无法确认此会话的归属。请使用 /new 开始私人会话。",
		LangTraditionalChinese: "無法確認此會話的歸屬。請使用 /new 開始私人會話。",
		LangJapanese:           "このセッションの所有者を確認できません。/new で個人用セッションを開始してください。",
		LangSpanish:            "No se puede verificar quién posee esta sesión. Usa /new para iniciar una sesión privada.",
	},
	MsgTargetSessionNotFound: {
		LangEnglish:            "⚠️ The selected session no longer exists. Refresh the session list and pick another one.",
		LangChinese:            "⚠️ 选中的会话已不存在，请刷新会话列表后重新选择",
		LangTraditionalChinese: "⚠️ 選中的會話已不存在，請重新整理會話列表後重新選擇",
		LangJapanese:           "⚠️ 選択したセッションはもう存在しません。セッション一覧を更新して選び直してください。",
		LangSpanish:            "⚠️ La sesión seleccionada ya no existe. Actualiza la lista de sesiones y elige otra.",
	},
	MsgSessionNotFound: {
		LangRussian:            "⚠️ Сессия истекла. Используйте /new, чтобы начать новую беседу.",
		LangEnglish:            "⚠️ Session expired. Use /new to start a fresh conversation.",
		LangChinese:            "⚠️ 会话已过期，请发送 /new 开始新会话",
		LangTraditionalChinese: "⚠️ 會話已過期，請發送 /new 開始新會話",
		LangJapanese:           "⚠️ セッションが期限切れです。/new で新しい会話を開始してください。",
		LangSpanish:            "⚠️ Sesión expirada. Usa /new para iniciar una nueva conversación.",
	},
	MsgThreadWriterConflict: {
		LangRussian:            "Диалог открыт в другом клиенте. Закройте его там и повторите попытку или начните новую сессию.",
		LangEnglish:            "This conversation is open in another client. Close it there and retry, or start a new session.",
		LangChinese:            "此会话正在另一个客户端中打开。请先在那里关闭后重试，或新建会话。",
		LangTraditionalChinese: "此對話正在另一個用戶端開啟。請先在那裡關閉後重試，或建立新對話。",
		LangJapanese:           "この会話は別のクライアントで開いています。そちらで閉じて再試行するか、新しいセッションを作成してください。",
		LangSpanish:            "Esta conversación está abierta en otro cliente. Ciérrala allí y vuelve a intentarlo, o inicia una sesión nueva.",
	},
	MsgAgentTurnReleaseReset: {
		LangRussian:            "Предыдущий процесс агента не завершился, поэтому сессия сброшена. Отправьте сообщение ещё раз.",
		LangEnglish:            "The previous agent process did not exit, so this session was reset. Please send your message again.",
		LangChinese:            "上一轮 Agent 进程未退出，已重置会话。请重新发送这条消息。",
		LangTraditionalChinese: "上一輪 Agent 程序未退出，已重設對話。請重新傳送這則訊息。",
		LangJapanese:           "前の Agent プロセスが終了しなかったため、セッションをリセットしました。メッセージをもう一度送信してください。",
		LangSpanish:            "El proceso anterior del agente no terminó, así que se reinició la sesión. Vuelve a enviar el mensaje.",
	},
	MsgFailedToStartAgentSession: {
		LangRussian:            "❌ Ошибка: не удалось запустить сессию агента",
		LangEnglish:            "❌ Error: failed to start agent session",
		LangChinese:            "❌ 错误: 启动 Agent 会话失败",
		LangTraditionalChinese: "❌ 錯誤: 啟動 Agent 會話失敗",
		LangJapanese:           "❌ エラー: Agentセッションの起動に失敗しました",
		LangSpanish:            "❌ Error: error al iniciar la sesión del agente",
	},
	MsgFailedToDeleteSession: {
		LangRussian:            "❌ %s: %v",
		LangEnglish:            "❌ %s: %v",
		LangChinese:            "❌ %s: %v",
		LangTraditionalChinese: "❌ %s: %v",
		LangJapanese:           "❌ %s: %v",
		LangSpanish:            "❌ %s: %v",
	},
	MsgEmptyResponse: {
		LangRussian:            "(пустой ответ)",
		LangEnglish:            "(empty response)",
		LangChinese:            "(空响应)",
		LangTraditionalChinese: "(空回應)",
		LangJapanese:           "（空のレスポンス）",
		LangSpanish:            "(respuesta vacía)",
	},
	MsgPermissionPrompt: {
		LangRussian:            "⚠️ **Запрос разрешения**\n\nАгент хочет использовать **%s**:\n\n```\n%s\n```\n\nОтветьте **разрешить**, **отклонить** или **разрешить всё**. Последний вариант включает авторазрешение до конца текущей сессии.",
		LangEnglish:            "⚠️ **Permission Request**\n\nAgent wants to use **%s**:\n\n```\n%s\n```\n\nReply **allow** / **deny** / **allow all** (skip all future prompts this session).",
		LangChinese:            "⚠️ **权限请求**\n\nAgent 想要使用 **%s**:\n\n```\n%s\n```\n\n回复 **允许** / **拒绝** / **允许所有**（本次会话不再提醒）。",
		LangTraditionalChinese: "⚠️ **權限請求**\n\nAgent 想要使用 **%s**:\n\n```\n%s\n```\n\n回覆 **允許** / **拒絕** / **允許所有**（本次會話不再提醒）。",
		LangJapanese:           "⚠️ **権限リクエスト**\n\nエージェントが **%s** を使用しようとしています:\n\n```\n%s\n```\n\n**allow** / **deny** / **allow all**（このセッション中は全て自動許可）で返信してください。",
		LangSpanish:            "⚠️ **Solicitud de permiso**\n\nEl agente quiere usar **%s**:\n\n```\n%s\n```\n\nResponda **allow** / **deny** / **allow all** (omitir futuras solicitudes en esta sesión).",
	},
	MsgPermissionAllowed: {
		LangRussian:            "✅ Разрешено, продолжаю...",
		LangEnglish:            "✅ Allowed, continuing...",
		LangChinese:            "✅ 已允许，继续执行...",
		LangTraditionalChinese: "✅ 已允許，繼續執行...",
		LangJapanese:           "✅ 許可しました。続行中...",
		LangSpanish:            "✅ Permitido, continuando...",
	},
	MsgPermissionApproveAll: {
		LangRussian:            "✅ Авторазрешение включено до конца текущей сессии.",
		LangEnglish:            "✅ All permissions auto-approved for this session.",
		LangChinese:            "✅ 本次会话已开启自动批准，后续权限请求将自动允许。",
		LangTraditionalChinese: "✅ 本次會話已開啟自動批准，後續權限請求將自動允許。",
		LangJapanese:           "✅ このセッションの全ての権限を自動承認に設定しました。",
		LangSpanish:            "✅ Todos los permisos se aprobarán automáticamente en esta sesión.",
	},
	MsgPermissionDenied: {
		LangRussian:            "❌ Отклонено. Агент прекратит использование этого инструмента.",
		LangEnglish:            "❌ Denied. Agent will stop this tool use.",
		LangChinese:            "❌ 已拒绝。Agent 将停止此工具使用。",
		LangTraditionalChinese: "❌ 已拒絕。Agent 將停止此工具使用。",
		LangJapanese:           "❌ 拒否しました。エージェントはこのツールの使用を中止します。",
		LangSpanish:            "❌ Denegado. El agente detendrá el uso de esta herramienta.",
	},
	MsgPermissionHint: {
		LangRussian:            "⚠️ Ожидаю решения. Ответьте **разрешить**, **отклонить** или **разрешить всё**. Последний вариант включает авторазрешение до конца сессии.",
		LangEnglish:            "⚠️ Waiting for permission response. Reply **allow** / **deny** / **allow all**.",
		LangChinese:            "⚠️ 等待权限响应。请回复 **允许** / **拒绝** / **允许所有**。",
		LangTraditionalChinese: "⚠️ 等待權限回應。請回覆 **允許** / **拒絕** / **允許所有**。",
		LangJapanese:           "⚠️ 権限の応答を待っています。**allow** / **deny** / **allow all** で返信してください。",
		LangSpanish:            "⚠️ Esperando respuesta de permiso. Responda **allow** / **deny** / **allow all**.",
	},
	MsgQuietOn: {
		LangRussian:            "🔇 Тихий режим включён — сообщения о рассуждениях и работе инструментов скрыты.",
		LangEnglish:            "🔇 Quiet mode ON — thinking and tool progress messages will be hidden.",
		LangChinese:            "🔇 安静模式已开启 — 将不再推送思考和工具调用进度消息。",
		LangTraditionalChinese: "🔇 安靜模式已開啟 — 將不再推送思考和工具調用進度訊息。",
		LangJapanese:           "🔇 静音モード ON — 思考とツール実行の進捗メッセージを非表示にします。",
		LangSpanish:            "🔇 Modo silencioso activado — los mensajes de progreso se ocultarán.",
	},
	MsgQuietOff: {
		LangRussian:            "🔔 Тихий режим выключен — сообщения о рассуждениях и работе инструментов видны.",
		LangEnglish:            "🔔 Quiet mode OFF — thinking and tool progress messages will be shown.",
		LangChinese:            "🔔 安静模式已关闭 — 将恢复推送思考和工具调用进度消息。",
		LangTraditionalChinese: "🔔 安靜模式已關閉 — 將恢復推送思考和工具調用進度訊息。",
		LangJapanese:           "🔔 静音モード OFF — 思考とツール実行の進捗メッセージを表示します。",
		LangSpanish:            "🔔 Modo silencioso desactivado — los mensajes de progreso se mostrarán.",
	},
	MsgDisplayModeCompact: {
		LangRussian:            "📋 Компактный режим — рассуждения и инструменты скрыты, каждый текстовый фрагмент отправляется отдельно.",
		LangEnglish:            "📋 Compact mode — thinking/tool hidden, each text segment sent separately.",
		LangChinese:            "📋 紧凑模式 — 隐藏思考和工具消息，每段文本独立发送。",
		LangTraditionalChinese: "📋 緊湊模式 — 隱藏思考和工具訊息，每段文字獨立發送。",
		LangJapanese:           "📋 コンパクトモード — 思考・ツール非表示、テキストは個別に送信。",
		LangSpanish:            "📋 Modo compacto — pensamiento/herramientas ocultos, cada segmento de texto enviado por separado.",
	},
	MsgQuietGlobalOn: {
		LangRussian:            "🔇 Общий тихий режим включён — рассуждения и ход работы инструментов скрыты во всех сессиях.",
		LangEnglish:            "🔇 Global quiet mode ON — all sessions will hide thinking and tool progress.",
		LangChinese:            "🔇 全局安静模式已开启 — 所有会话将不再推送思考和工具调用进度消息。",
		LangTraditionalChinese: "🔇 全域安靜模式已開啟 — 所有會話將不再推送思考和工具調用進度訊息。",
		LangJapanese:           "🔇 グローバル静音モード ON — 全セッションで思考とツール進捗を非表示にします。",
		LangSpanish:            "🔇 Modo silencioso global activado — todas las sesiones ocultarán los mensajes de progreso.",
	},
	MsgQuietGlobalOff: {
		LangRussian:            "🔔 Общий тихий режим выключен — рассуждения и ход работы инструментов видны во всех сессиях.",
		LangEnglish:            "🔔 Global quiet mode OFF — all sessions will show thinking and tool progress.",
		LangChinese:            "🔔 全局安静模式已关闭 — 所有会话将恢复推送思考和工具调用进度消息。",
		LangTraditionalChinese: "🔔 全域安靜模式已關閉 — 所有會話將恢復推送思考和工具調用進度訊息。",
		LangJapanese:           "🔔 グローバル静音モード OFF — 全セッションで思考とツール進捗を表示します。",
		LangSpanish:            "🔔 Modo silencioso global desactivado — todas las sesiones mostrarán los mensajes de progreso.",
	},
	MsgModeChanged: {
		LangRussian:            "🔄 Режим разрешений изменён на **%s**. Он будет использоваться в новых сессиях.",
		LangEnglish:            "🔄 Permission mode switched to **%s**. New sessions will use this mode.",
		LangChinese:            "🔄 权限模式已切换为 **%s**，新会话将使用此模式。",
		LangTraditionalChinese: "🔄 權限模式已切換為 **%s**，新會話將使用此模式。",
		LangJapanese:           "🔄 権限モードを **%s** に切り替えました。新しいセッションで有効になります。",
		LangSpanish:            "🔄 Modo de permisos cambiado a **%s**. Las nuevas sesiones usarán este modo.",
	},
	MsgModeNotSupported: {
		LangRussian:            "Этот агент не поддерживает смену режима разрешений.",
		LangEnglish:            "This agent does not support permission mode switching.",
		LangChinese:            "当前 Agent 不支持权限模式切换。",
		LangTraditionalChinese: "當前 Agent 不支援權限模式切換。",
		LangJapanese:           "このエージェントは権限モードの切り替えをサポートしていません。",
		LangSpanish:            "Este agente no soporta el cambio de modo de permisos.",
	},
	MsgSessionRestarting: {
		LangRussian:            "🔄 Процесс сессии завершился, перезапускаю...",
		LangEnglish:            "🔄 Session process exited, restarting...",
		LangChinese:            "🔄 会话进程已退出，正在重启...",
		LangTraditionalChinese: "🔄 會話進程已退出，正在重啟...",
		LangJapanese:           "🔄 セッションプロセスが終了しました。再起動中...",
		LangSpanish:            "🔄 El proceso de sesión finalizó, reiniciando...",
	},
	MsgSessionNotStarted: {
		LangRussian:            "(новая — ещё не запущена)",
		LangEnglish:            "(new — not yet started)",
		LangChinese:            "(新会话 — 尚未开始)",
		LangTraditionalChinese: "(新會話 — 尚未開始)",
		LangJapanese:           "(新規 — まだ開始されていません)",
		LangSpanish:            "(nuevo — aún no iniciado)",
	},
	MsgUntitled: {
		LangRussian:            "(без названия)",
		LangEnglish:            "(untitled)",
		LangChinese:            "(未命名)",
		LangTraditionalChinese: "(未命名)",
		LangJapanese:           "(無題)",
		LangSpanish:            "(sin título)",
	},
	MsgLangChanged: {
		LangRussian:            "🌐 Выбран язык: **%s**.",
		LangEnglish:            "🌐 Language switched to **%s**.",
		LangChinese:            "🌐 语言已切换为 **%s**。",
		LangTraditionalChinese: "🌐 語言已切換為 **%s**。",
		LangJapanese:           "🌐 言語を **%s** に切り替えました。",
		LangSpanish:            "🌐 Idioma cambiado a **%s**.",
	},
	MsgLangInvalid: {
		LangRussian:            "Неизвестный язык. Доступны: `en`, `zh`, `zh-TW`, `ja`, `es`, `ru`, `auto`.",
		LangEnglish:            "Unknown language. Supported: `en`, `zh`, `zh-TW`, `ja`, `es`, `ru`, `auto`.",
		LangChinese:            "未知语言。支持: `en`, `zh`, `zh-TW`, `ja`, `es`, `ru`, `auto`。",
		LangTraditionalChinese: "未知語言。支援: `en`, `zh`, `zh-TW`, `ja`, `es`, `ru`, `auto`。",
		LangJapanese:           "不明な言語です。対応: `en`, `zh`, `zh-TW`, `ja`, `es`, `ru`, `auto`。",
		LangSpanish:            "Idioma desconocido. Soportados: `en`, `zh`, `zh-TW`, `ja`, `es`, `ru`, `auto`.",
	},
	MsgLangCurrent: {
		LangRussian:            "🌐 Текущий язык: **%s**\n\nИспользование: /lang <en|zh|zh-TW|ja|es|ru|auto>",
		LangEnglish:            "🌐 Current language: **%s**\n\nUsage: /lang <en|zh|zh-TW|ja|es|ru|auto>",
		LangChinese:            "🌐 当前语言: **%s**\n\n用法: /lang <en|zh|zh-TW|ja|es|ru|auto>",
		LangTraditionalChinese: "🌐 當前語言: **%s**\n\n用法: /lang <en|zh|zh-TW|ja|es|ru|auto>",
		LangJapanese:           "🌐 現在の言語: **%s**\n\n使い方: /lang <en|zh|zh-TW|ja|es|ru|auto>",
		LangSpanish:            "🌐 Idioma actual: **%s**\n\nUso: /lang <en|zh|zh-TW|ja|es|ru|auto>",
	},
	MsgUnknownCommand: {
		LangRussian:            "`%s` — не команда cc-connect, передаю агенту...",
		LangEnglish:            "`%s` is not a cc-connect command, forwarding to agent...",
		LangChinese:            "`%s` 不是 cc-connect 命令，已转发给 Agent 处理...",
		LangTraditionalChinese: "`%s` 不是 cc-connect 命令，已轉發給 Agent 處理...",
		LangJapanese:           "`%s` は cc-connect のコマンドではありません。エージェントに転送します...",
		LangSpanish:            "`%s` no es un comando de cc-connect, reenviando al agente...",
	},
	MsgTeamWelcomeRules: {
		LangRussian:            "Список команд — /help, новый диалог — /new. Команды управления доступны только для ваших отслеживаемых сессий. В общих чатах часть команд недоступна. Рабочие каталоги могут быть общими. Не отправляйте секреты и не рассчитывайте на изоляцию файловой системы.",
		LangEnglish:            "Use /help for available commands and /new for a fresh conversation. Session commands only access your own tracked sessions; shared conversations have fewer session controls. Working directories may be shared: do not send secrets or assume filesystem isolation.",
		LangChinese:            "输入 /help 查看可用命令，/new 开始新会话。会话命令只访问归属于自己的记录，共享会话的管理功能受限。工作目录可能共用，请勿发送密钥，也不要把会话隔离当作文件隔离。",
		LangTraditionalChinese: "輸入 /help 查看可用命令，/new 開始新會話。會話命令只存取歸屬自己的記錄，共享會話的管理功能受限。工作目錄可能共用，請勿傳送金鑰，也不要將會話隔離視為檔案隔離。",
		LangJapanese:           "/help で使えるコマンドを確認し、/new で新しい会話を開始できます。セッション操作は自分の記録に限定され、共有会話では一部の操作を利用できません。作業ディレクトリは共有される場合があります。秘密情報を送信せず、ファイルの分離は保証されない点にご注意ください。",
		LangSpanish:            "Usa /help para ver los comandos y /new para iniciar otra conversación. Solo puedes gestionar tus sesiones registradas; las conversaciones compartidas tienen menos controles. El directorio de trabajo puede ser compartido: no envíes secretos ni supongas que los archivos están aislados.",
	},

	MsgWelcome: {
		LangRussian:            "👋 Привет! Я cc-connect, ваш помощник для общения с **%s**.\n\nПросто отправьте сообщение агенту. Введите /help, чтобы увидеть встроенные команды.",
		LangEnglish:            "👋 Hi! I'm cc-connect, bridging you to **%s**.\n\nJust send a message to chat with the agent. Type /help to see built-in commands.",
		LangChinese:            "👋 你好！我是 cc-connect，已为你连接到 **%s**。\n\n直接发送消息即可与 Agent 对话。输入 /help 查看内置命令。",
		LangTraditionalChinese: "👋 你好！我是 cc-connect，已為你連接到 **%s**。\n\n直接發送訊息即可與 Agent 對話。輸入 /help 查看內建命令。",
		LangJapanese:           "👋 こんにちは！cc-connect が **%s** に接続しました。\n\nメッセージを送信すればエージェントと会話できます。/help で組み込みコマンド一覧を確認できます。",
		LangSpanish:            "👋 ¡Hola! Soy cc-connect, conectándote con **%s**.\n\nEnvía un mensaje para chatear con el agente. Usa /help para ver los comandos integrados.",
	},
	MsgHelp: {
		LangRussian: "📖 Доступные команды\n" +
			"\n" +
			"/new [name]\n" +
			"  Начать новую сессию\n" +
			"\n" +
			"/list\n" +
			"  Список сессий агента\n" +
			"\n" +
			"/search <keyword>\n" +
			"  Поиск по именам, ID и сохранённой истории сессий\n" +
			"\n" +
			"/switch <number>\n" +
			"  Возобновить сессию по номеру в списке\n" +
			"\n" +
			"/delete <number>|1,2,3|3-7|1,3-5,8\n" +
			"  Удалить сессии по номерам в списке\n" +
			"\n" +
			"/name [number] <text>\n" +
			"  Назвать сессию для удобства поиска\n" +
			"\n" +
			"/current\n" +
			"  Показать текущую активную сессию\n" +
			"\n" +
			"/history [n]\n" +
			"  Последние n сообщений (по умолчанию 10)\n" +
			"\n" +
			"/provider [list|add|remove|switch|clear]\n" +
			"  Управление провайдерами API\n" +
			"\n" +
			"/memory [add|global|global add]\n" +
			"  Просмотр и изменение файлов памяти агента\n" +
			"\n" +
			"/allow <tool>\n" +
			"  Заранее разрешить инструмент (со следующей сессии)\n" +
			"\n" +
			"/model [switch <name>]\n" +
			"  Просмотр и смена модели\n" +
			"\n" +
			"/reasoning [level]\n" +
			"  Просмотр и смена уровня рассуждений\n" +
			"\n" +
			"/mode [name]\n" +
			"  Просмотр и смена режима разрешений\n" +
			"\n" +
			"/lang [en|zh|zh-TW|ja|es|ru|auto]\n" +
			"  Просмотр и смена языка\n" +
			"\n" +
			"/compress\n" +
			"  Сжать контекст беседы\n" +
			"\n" +
			"/tts [always|voice_only]\n" +
			"  Просмотр и смена режима озвучивания\n" +
			"\n" +
			"/shell [--timeout <sec>] <command>\n" +
			"  Выполнить команду оболочки и вернуть вывод (сокращение с префиксом !: !cmd)\n" +
			"\n" +
			"/show <ref>\n" +
			"  Показать файл, каталог или фрагмент кода по ссылке\n" +
			"\n" +
			"/dir [path|reset]\n" +
			"  Просмотр, смена или сброс рабочего каталога агента\n" +
			"\n" +
			"/stop\n" +
			"  Остановить выполнение\n" +
			"\n" +
			"/cron [add|list|exec|del|enable|disable]\n" +
			"  Управление задачами по расписанию\n" +
			"\n" +
			"/timer [add|list|del|mute|unmute]\n" +
			"  Управление разовыми таймерами\n" +
			"\n" +
			"/heartbeat [status|pause|resume|run|interval]\n" +
			"  Управление периодическим запуском\n" +
			"\n" +
			"/commands [add|del]\n" +
			"  Управление пользовательскими командами\n" +
			"\n" +
			"/alias [add|del]\n" +
			"  Управление псевдонимами команд (например, помощь → /help)\n" +
			"\n" +
			"/skills\n" +
			"  Список навыков агента (из SKILL.md)\n" +
			"\n" +
			"/config [get|set|reload] [key] [value]\n" +
			"  Просмотр и изменение настроек во время работы\n" +
			"\n" +
			"/bind [project|remove]\n" +
			"  Управление связями между ботами в групповом чате\n" +
			"\n" +
			"/workspace [init]\n" +
			"  Управление рабочими пространствами\n" +
			"\n" +
			"/doctor\n" +
			"  Диагностика системы\n" +
			"\n" +
			"/usage\n" +
			"  Использование квот аккаунта и модели\n" +
			"\n" +
			"/upgrade\n" +
			"  Проверить обновления и обновить программу\n" +
			"\n" +
			"/restart\n" +
			"  Перезапустить службу cc-connect\n" +
			"\n" +
			"/status\n" +
			"  Показать состояние системы\n" +
			"\n" +
			"/version\n" +
			"  Показать версию cc-connect\n" +
			"\n" +
			"/whoami\n" +
			"  Показать ваш User ID (для allow_from / admin_from)\n" +
			"\n" +
			"/help\n" +
			"  Показать эту справку\n" +
			"\n" +
			"Подсказка: команды можно сокращать, например `/pro l` = `/provider list`, `/sw 2` = `/switch 2`.\n" +
			"\n" +
			"Пользовательские команды: добавьте через `/commands add` или `[[commands]]` в config.toml.\n" +
			"\n" +
			"Псевдонимы команд: используйте `/alias add <trigger> <command>` или `[[aliases]]` в config.toml.\n" +
			"\n" +
			"Навыки агента: автоматически обнаруживаются в .claude/skills/<name>/SKILL.md и других каталогах.\n" +
			"\n" +
			"Режимы разрешений: default / edit / plan / yolo",
		LangEnglish: "📖 Available Commands\n\n" +
			"/new [name]\n  Start a new session\n\n" +
			"/list\n  List agent sessions\n\n" +
			"/search <keyword>\n  Search session names, IDs and saved history\n\n" +
			"/switch <number>\n  Resume a session by its list number\n\n" +
			"/delete <number>|1,2,3|3-7|1,3-5,8\n  Delete sessions by list number(s)\n\n" +
			"/name [number] <text>\n  Name a session for easy identification\n\n" +
			"/current\n  Show current active session\n\n" +
			"/history [n]\n  Show last n messages (default 10)\n\n" +
			"/provider [list|add|remove|switch|clear]\n  Manage API providers\n\n" +
			"/memory [add|global|global add]\n  View/edit agent memory files\n\n" +
			"/allow <tool>\n  Pre-allow a tool (next session)\n\n" +
			"/model [switch <name>]\n  View/switch model\n\n" +
			"/reasoning [level]\n  View/switch reasoning effort\n\n" +
			"/mode [name]\n  View/switch permission mode\n\n" +
			"/lang [en|zh|zh-TW|ja|es|ru|auto]\n  View/switch language\n\n" +
			"/compress\n  Compress conversation context\n\n" +
			"/goal [set|edit|show|pause|resume|clear|budget]\n  Manage native goals\n\n" +
			"/tts [always|voice_only]\n  View/switch text-to-speech mode\n\n" +
			"/shell [--timeout <sec>] <command>\n  Run a shell command and return the output (! prefix shortcut: !cmd)\n\n" +
			"/show <ref>\n  View a file, directory, or code snippet by reference\n\n" +
			"/dir [path|reset]\n  Show, switch, or reset agent working directory\n\n" +
			"/stop\n  Stop current execution\n\n" +
			"/cron [add|list|exec|del|enable|disable]\n  Manage scheduled tasks\n\n" +
			"/timer [add|list|del|mute|unmute]\n  Manage one-shot timers\n\n" +
			"/heartbeat [status|pause|resume|run|interval]\n  Manage heartbeat\n\n" +
			"/commands [add|del]\n  Manage custom slash commands\n\n" +
			"/alias [add|del]\n  Manage command aliases (e.g. 帮助 → /help)\n\n" +
			"/skills\n  List agent skills (from SKILL.md)\n\n" +
			"/config [get|set|reload] [key] [value]\n  View/update runtime configuration\n\n" +
			"/bind [project|remove]\n  Manage relay binding in group chats\n\n" +
			"/workspace [init]\n  Manage workspace\n\n" +
			"/doctor\n  Run system diagnostics\n\n" +
			"/usage\n  Show account/model quota usage\n\n" +
			"/upgrade\n  Check for updates and self-update\n\n" +
			"/restart\n  Restart cc-connect service\n\n" +
			"/status\n  Show system status\n\n" +
			"/version\n  Show cc-connect version\n\n" +
			"/whoami\n  Show your User ID (for allow_from / admin_from)\n\n" +
			"/help\n  Show this help\n\n" +
			"Tip: Commands support prefix matching, e.g. `/pro l` = `/provider list`, `/sw 2` = `/switch 2`.\n\n" +
			"Custom commands: define via `/commands add` or `[[commands]]` in config.toml.\n\n" +
			"Command aliases: use `/alias add <trigger> <command>` or `[[aliases]]` in config.toml.\n\n" +
			"Agent skills: auto-discovered from .claude/skills/<name>/SKILL.md etc.\n\n" +
			"Permission modes: default / edit / plan / yolo",
		LangChinese: "📖 可用命令\n\n" +
			"/new [名称]\n  创建新会话\n\n" +
			"/list\n  列出 Agent 会话列表\n\n" +
			"/search <关键词>\n  搜索会话名称、ID 和已保存历史\n\n" +
			"/switch <序号>\n  按列表序号切换会话\n\n" +
			"/delete <序号>|1,2,3|3-7|1,3-5,8\n  按列表序号批量/单个删除会话\n\n" +
			"/name [序号] <名称>\n  给会话命名，方便识别\n\n" +
			"/current\n  查看当前活跃会话\n\n" +
			"/history [n]\n  查看最近 n 条消息（默认 10）\n\n" +
			"/provider [list|add|remove|switch|clear]\n  管理 API Provider\n\n" +
			"/memory [add|global|global add]\n  查看/编辑 Agent 记忆文件\n\n" +
			"/allow <工具名>\n  预授权工具（下次会话生效）\n\n" +
			"/model [switch <名称>]\n  查看/切换模型\n\n" +
			"/reasoning [级别]\n  查看/切换推理强度\n\n" +
			"/mode [名称]\n  查看/切换权限模式\n\n" +
			"/lang [en|zh|zh-TW|ja|es|ru|auto]\n  查看/切换语言\n\n" +
			"/compress\n  压缩会话上下文\n\n" +
			"/goal [set|edit|show|pause|resume|clear|budget]\n  管理原生 Goal\n\n" +
			"/tts [always|voice_only]\n  查看/切换语音合成模式\n\n" +
			"/shell [--timeout <秒>] <命令>\n  执行 Shell 命令并返回结果（快捷方式：!命令）\n\n" +
			"/show <引用>\n  按引用查看文件、目录或代码片段\n\n" +
			"/dir [路径|reset]\n  查看、切换或重置 Agent 工作目录\n\n" +
			"/stop\n  停止当前执行\n\n" +
			"/cron [add|list|exec|del|enable|disable]\n  管理定时任务\n\n" +
			"/timer [add|list|del|mute|unmute]\n  管理一次性定时器\n\n" +
			"/heartbeat [status|pause|resume|run|interval]\n  管理心跳\n\n" +
			"/commands [add|del]\n  管理自定义命令\n\n" +
			"/alias [add|del]\n  管理命令别名（如 帮助 → /help）\n\n" +
			"/skills\n  列出 Agent Skills（来自 SKILL.md）\n\n" +
			"/config [get|set|reload] [key] [value]\n  查看/修改运行时配置\n\n" +
			"/bind [项目名|remove]\n  管理群聊中继绑定\n\n" +
			"/workspace [init]\n  管理工作区\n\n" +
			"/doctor\n  运行系统诊断\n\n" +
			"/usage\n  查看账号/模型限额使用情况\n\n" +
			"/upgrade\n  检查更新并自动升级\n\n" +
			"/restart\n  重启 cc-connect 服务\n\n" +
			"/status\n  查看系统状态\n\n" +
			"/version\n  查看 cc-connect 版本\n\n" +
			"/whoami\n  查看你的 User ID（用于 allow_from / admin_from 配置）\n\n" +
			"/help\n  显示此帮助\n\n" +
			"提示：命令支持前缀匹配，如 `/pro l` = `/provider list`，`/sw 2` = `/switch 2`。\n\n" +
			"自定义命令：通过 `/commands add` 添加，或在 config.toml 中配置 `[[commands]]`。\n\n" +
			"命令别名：使用 `/alias add <触发词> <命令>` 或在 config.toml 中配置 `[[aliases]]`。\n\n" +
			"Agent Skills：自动发现自 .claude/skills/<name>/SKILL.md 等目录。\n\n" +
			"权限模式：default / edit / plan / yolo",
		LangTraditionalChinese: "📖 可用命令\n\n" +
			"/new [名稱]\n  建立新會話\n\n" +
			"/list\n  列出 Agent 會話列表\n\n" +
			"/search <關鍵詞>\n  搜尋會話名稱、ID 和已儲存歷史\n\n" +
			"/switch <序號>\n  按列表序號切換會話\n\n" +
			"/delete <序號>|1,2,3|3-7|1,3-5,8\n  按列表序號批量/單筆刪除會話\n\n" +
			"/name [序號] <名稱>\n  為會話命名，方便辨識\n\n" +
			"/current\n  查看當前活躍會話\n\n" +
			"/history [n]\n  查看最近 n 條訊息（預設 10）\n\n" +
			"/provider [list|add|remove|switch|clear]\n  管理 API Provider\n\n" +
			"/memory [add|global|global add]\n  查看/編輯 Agent 記憶檔案\n\n" +
			"/allow <工具名>\n  預授權工具（下次會話生效）\n\n" +
			"/model [switch <名稱>]\n  查看/切換模型\n\n" +
			"/reasoning [級別]\n  查看/切換推理強度\n\n" +
			"/mode [名稱]\n  查看/切換權限模式\n\n" +
			"/lang [en|zh|zh-TW|ja|es|ru|auto]\n  查看/切換語言\n\n" +
			"/compress\n  壓縮會話上下文\n\n" +
			"/goal [set|edit|show|pause|resume|clear|budget]\n  管理原生 Goal\n\n" +
			"/tts [always|voice_only]\n  查看/切換語音合成模式\n\n" +
			"/shell [--timeout <秒>] <命令>\n  執行 Shell 命令並返回結果（快捷方式：!命令）\n\n" +
			"/dir [路徑|reset]\n  查看、切換或重置 Agent 工作目錄\n\n" +
			"/stop\n  停止當前執行\n\n" +
			"/cron [add|list|exec|del|enable|disable]\n  管理定時任務\n\n" +
			"/timer [add|list|del|mute|unmute]\n  管理一次性定時器\n\n" +
			"/heartbeat [status|pause|resume|run|interval]\n  管理心跳\n\n" +
			"/commands [add|del]\n  管理自訂命令\n\n" +
			"/alias [add|del]\n  管理命令別名（如 幫助 → /help）\n\n" +
			"/skills\n  列出 Agent Skills（來自 SKILL.md）\n\n" +
			"/config [get|set|reload] [key] [value]\n  查看/修改執行階段配置\n\n" +
			"/bind [項目名|remove]\n  管理群聊中繼綁定\n\n" +
			"/workspace [init]\n  管理工作區\n\n" +
			"/doctor\n  執行系統診斷\n\n" +
			"/usage\n  查看帳號/模型限額使用情況\n\n" +
			"/upgrade\n  檢查更新並自動升級\n\n" +
			"/restart\n  重啟 cc-connect 服務\n\n" +
			"/status\n  查看系統狀態\n\n" +
			"/version\n  查看 cc-connect 版本\n\n" +
			"/whoami\n  查看你的 User ID（用於 allow_from / admin_from 設定）\n\n" +
			"/help\n  顯示此說明\n\n" +
			"提示：命令支持前綴匹配，如 `/pro l` = `/provider list`，`/sw 2` = `/switch 2`。\n\n" +
			"自訂命令：透過 `/commands add` 新增，或在 config.toml 中配置 `[[commands]]`。\n\n" +
			"命令別名：使用 `/alias add <觸發詞> <命令>` 或在 config.toml 中配置 `[[aliases]]`。\n\n" +
			"Agent Skills：自動發現自 .claude/skills/<name>/SKILL.md 等目錄。\n\n" +
			"權限模式：default / edit / plan / yolo",
		LangJapanese: "📖 利用可能なコマンド\n\n" +
			"/new [名前]\n  新しいセッションを開始\n\n" +
			"/list\n  エージェントセッション一覧\n\n" +
			"/switch <番号>\n  リスト番号でセッションを切り替え\n\n" +
			"/delete <番号>|1,2,3|3-7|1,3-5,8\n  リスト番号でセッションを単体/複数削除\n\n" +
			"/name [番号] <名前>\n  セッションに名前を付ける\n\n" +
			"/current\n  現在のアクティブセッションを表示\n\n" +
			"/history [n]\n  直近 n 件のメッセージを表示（デフォルト 10）\n\n" +
			"/provider [list|add|remove|switch|clear]\n  API プロバイダ管理\n\n" +
			"/memory [add|global|global add]\n  エージェントメモリの表示/編集\n\n" +
			"/allow <ツール名>\n  ツールを事前許可（次のセッションで有効）\n\n" +
			"/model [switch <名前>]\n  モデルの表示/切り替え\n\n" +
			"/reasoning [レベル]\n  推論レベルの表示/切り替え\n\n" +
			"/mode [名前]\n  権限モードの表示/切り替え\n\n" +
			"/lang [en|zh|zh-TW|ja|es|ru|auto]\n  言語の表示/切り替え\n\n" +
			"/compress\n  会話コンテキストを圧縮\n\n" +
			"/goal [set|edit|show|pause|resume|clear|budget]\n  ネイティブ Goal の管理\n\n" +
			"/tts [always|voice_only]\n  音声合成モードの表示/切り替え\n\n" +
			"/shell [--timeout <秒>] <コマンド>\n  シェルコマンドを実行して結果を返す（ショートカット：!コマンド）\n\n" +
			"/dir [パス|reset]\n  エージェントの作業ディレクトリを表示/切り替え/リセット\n\n" +
			"/stop\n  現在の実行を停止\n\n" +
			"/cron [add|list|exec|del|enable|disable]\n  スケジュールタスク管理\n\n" +
			"/timer [add|list|del|mute|unmute]\n  ワンショットタイマー管理\n\n" +
			"/heartbeat [status|pause|resume|run|interval]\n  ハートビート管理\n\n" +
			"/commands [add|del]\n  カスタムコマンド管理\n\n" +
			"/alias [add|del]\n  コマンドエイリアス管理（例: ヘルプ → /help）\n\n" +
			"/skills\n  エージェントスキル一覧（SKILL.md から）\n\n" +
			"/config [get|set|reload] [key] [value]\n  ランタイム設定の表示/変更\n\n" +
			"/bind [プロジェクト|remove]\n  グループチャットのリレー管理\n\n" +
			"/workspace [init]\n  ワークスペース管理\n\n" +
			"/doctor\n  システム診断を実行\n\n" +
			"/usage\n  アカウント/モデル使用量を表示\n\n" +
			"/upgrade\n  アップデートを確認して自動更新\n\n" +
			"/restart\n  cc-connect サービスを再起動\n\n" +
			"/status\n  システム状態を表示\n\n" +
			"/version\n  cc-connect のバージョンを表示\n\n" +
			"/whoami\n  あなたの User ID を表示（allow_from / admin_from 設定用）\n\n" +
			"/help\n  このヘルプを表示\n\n" +
			"ヒント：コマンドはプレフィックスマッチに対応しています。例: `/pro l` = `/provider list`、`/sw 2` = `/switch 2`。\n\n" +
			"カスタムコマンド: `/commands add` または config.toml の `[[commands]]` で定義。\n\n" +
			"コマンドエイリアス: `/alias add <トリガー> <コマンド>` または config.toml の `[[aliases]]` で定義。\n\n" +
			"エージェントスキル: .claude/skills/<name>/SKILL.md などから自動検出。\n\n" +
			"権限モード: default / edit / plan / yolo",
		LangSpanish: "📖 Comandos disponibles\n\n" +
			"/new [nombre]\n  Iniciar una nueva sesión\n\n" +
			"/list\n  Listar sesiones del agente\n\n" +
			"/switch <número>\n  Reanudar sesión por su número en la lista\n\n" +
			"/delete <número>|1,2,3|3-7|1,3-5,8\n  Eliminar una o varias sesiones por número de lista\n\n" +
			"/name [número] <texto>\n  Nombrar una sesión para fácil identificación\n\n" +
			"/current\n  Mostrar sesión activa actual\n\n" +
			"/history [n]\n  Mostrar últimos n mensajes (por defecto 10)\n\n" +
			"/provider [list|add|remove|switch|clear]\n  Gestionar proveedores API\n\n" +
			"/memory [add|global|global add]\n  Ver/editar archivos de memoria del agente\n\n" +
			"/allow <herramienta>\n  Pre-autorizar herramienta (próxima sesión)\n\n" +
			"/model [switch <nombre>]\n  Ver/cambiar modelo\n\n" +
			"/reasoning [nivel]\n  Ver/cambiar nivel de razonamiento\n\n" +
			"/mode [nombre]\n  Ver/cambiar modo de permisos\n\n" +
			"/lang [en|zh|zh-TW|ja|es|ru|auto]\n  Ver/cambiar idioma\n\n" +
			"/compress\n  Comprimir contexto de conversación\n\n" +
			"/goal [set|edit|show|pause|resume|clear|budget]\n  Gestionar objetivos nativos\n\n" +
			"/tts [always|voice_only]\n  Ver/cambiar modo de síntesis de voz\n\n" +
			"/shell [--timeout <seg>] <comando>\n  Ejecutar un comando shell y devolver la salida (atajo: !comando)\n\n" +
			"/dir [ruta|reset]\n  Ver, cambiar o restablecer el directorio de trabajo del agente\n\n" +
			"/stop\n  Detener ejecución actual\n\n" +
			"/cron [add|list|exec|del|enable|disable]\n  Gestionar tareas programadas\n\n" +
			"/timer [add|list|del|mute|unmute]\n  Gestionar temporizadores de uso único\n\n" +
			"/heartbeat [status|pause|resume|run|interval]\n  Gestionar heartbeat\n\n" +
			"/commands [add|del]\n  Gestionar comandos personalizados\n\n" +
			"/alias [add|del]\n  Gestionar alias de comandos (ej. ayuda → /help)\n\n" +
			"/skills\n  Listar skills del agente (desde SKILL.md)\n\n" +
			"/config [get|set|reload] [key] [value]\n  Ver/actualizar configuración en tiempo de ejecución\n\n" +
			"/bind [proyecto|remove]\n  Gestionar retransmisión en chats de grupo\n\n" +
			"/workspace [init]\n  Gestionar workspace\n\n" +
			"/doctor\n  Ejecutar diagnósticos del sistema\n\n" +
			"/usage\n  Mostrar uso de cuota de cuenta/modelo\n\n" +
			"/upgrade\n  Buscar actualizaciones y auto-actualizar\n\n" +
			"/restart\n  Reiniciar el servicio cc-connect\n\n" +
			"/status\n  Mostrar estado del sistema\n\n" +
			"/version\n  Mostrar versión de cc-connect\n\n" +
			"/whoami\n  Mostrar tu User ID (para allow_from / admin_from)\n\n" +
			"/help\n  Mostrar esta ayuda\n\n" +
			"Consejo: Los comandos admiten coincidencia por prefijo, ej. `/pro l` = `/provider list`, `/sw 2` = `/switch 2`.\n\n" +
			"Comandos personalizados: use `/commands add` o defina `[[commands]]` en config.toml.\n\n" +
			"Alias de comandos: use `/alias add <trigger> <comando>` o `[[aliases]]` en config.toml.\n\n" +
			"Skills del agente: descubiertos de .claude/skills/<name>/SKILL.md etc.\n\n" +
			"Modos de permisos: default / edit / plan / yolo",
	},
	MsgHelpTitle: {
		LangRussian:            "Справка cc-connect",
		LangEnglish:            "cc-connect Help",
		LangChinese:            "cc-connect 帮助",
		LangTraditionalChinese: "cc-connect 說明",
		LangJapanese:           "cc-connect ヘルプ",
		LangSpanish:            "cc-connect Ayuda",
	},
	MsgHelpSessionSection: {
		LangRussian: "**Управление сессиями**\n/new [name] — Начать новую сессию\n/list — Список сессий агента\n/search <keyword> — Поиск сессий\n/switch <number> — Возобновить сессию\n/delete <number>|1,2,3|3-7|1,3-5,8 — Удалить сессии\n/name [number] <text> — Назвать сессию\n/current — Показать активную сессию\n/history [n] — Последние n сообщений",
		LangEnglish: "**Session Management**\n" +
			"/new [name] — Start a new session\n" +
			"/list — List agent sessions\n" +
			"/search <keyword> — Search sessions\n" +
			"/switch <number> — Resume a session\n" +
			"/delete <number>|1,2,3|3-7|1,3-5,8 — Delete session(s)\n" +
			"/name [number] <text> — Name a session\n" +
			"/current — Show active session\n" +
			"/history [n] — Show last n messages\n" +
			"/bg — Move the running task to background\n" +
			"/bg list [page] — List background tasks\n" +
			"/bg history [page] — Browse previous conversations\n" +
			"/bg show <n> — View the question and latest result\n" +
			"/bg allow|deny <n> — Respond to a permission request\n" +
			"/bg stop <n> — Stop a background task\n" +
			"/fg [n] — Choose a conversation or bring it back",
		LangChinese: "**会话管理**\n" +
			"/new [名称] — 创建新会话\n" +
			"/list — 列出会话列表\n" +
			"/search <关键词> — 搜索会话\n" +
			"/switch <序号> — 切换会话\n" +
			"/delete <序号>|1,2,3|3-7|1,3-5,8 — 删除会话\n" +
			"/name [序号] <名称> — 命名会话\n" +
			"/current — 查看当前会话\n" +
			"/history [n] — 查看最近 n 条消息\n" +
			"/bg — 把运行中的任务转入后台\n" +
			"/bg list [页码] — 查看后台任务\n" +
			"/bg history [页码] — 浏览历史会话\n" +
			"/bg show <序号> — 查看问题和最近结果\n" +
			"/bg allow|deny <序号> — 处理权限请求\n" +
			"/bg stop <序号> — 停止后台任务\n" +
			"/fg [序号] — 选择会话或切回前台",
		LangTraditionalChinese: "**會話管理**\n" +
			"/new [名稱] — 建立新會話\n" +
			"/list — 列出會話列表\n" +
			"/search <關鍵詞> — 搜尋會話\n" +
			"/switch <序號> — 切換會話\n" +
			"/delete <序號>|1,2,3|3-7|1,3-5,8 — 刪除會話\n" +
			"/name [序號] <名稱> — 命名會話\n" +
			"/current — 查看當前會話\n" +
			"/history [n] — 查看最近 n 條訊息\n" +
			"/bg — 把執行中的任務轉入背景\n" +
			"/bg list [頁碼] — 查看背景任務\n" +
			"/bg history [頁碼] — 瀏覽歷史會話\n" +
			"/bg show <序號> — 查看問題和最近結果\n" +
			"/bg allow|deny <序號> — 處理權限請求\n" +
			"/bg stop <序號> — 停止背景任務\n" +
			"/fg [序號] — 選擇會話或切回前景",
		LangJapanese: "**セッション管理**\n" +
			"/new [名前] — 新しいセッションを開始\n" +
			"/list — セッション一覧\n" +
			"/search <キーワード> — セッション検索\n" +
			"/switch <番号> — セッション切り替え\n" +
			"/delete <番号>|1,2,3|3-7|1,3-5,8 — セッション削除\n" +
			"/name [番号] <名前> — セッションに名前を付ける\n" +
			"/current — 現在のセッションを表示\n" +
			"/history [n] — 直近 n 件のメッセージを表示\n" +
			"/bg — 実行中のタスクをバックグラウンドへ\n" +
			"/bg list [ページ] — バックグラウンドタスク一覧\n" +
			"/bg history [ページ] — 過去の会話を一覧表示\n" +
			"/bg show <番号> — 質問と最新の結果を表示\n" +
			"/bg allow|deny <番号> — 権限リクエストに応答\n" +
			"/bg stop <番号> — バックグラウンドタスクを停止\n" +
			"/fg [番号] — 会話を選択するか前面に戻す",
		LangSpanish: "**Gestión de sesiones**\n" +
			"/new [nombre] — Iniciar nueva sesión\n" +
			"/list — Listar sesiones\n" +
			"/search <keyword> — Buscar sesiones\n" +
			"/switch <número> — Reanudar sesión\n" +
			"/delete <número>|1,2,3|3-7|1,3-5,8 — Eliminar sesión(es)\n" +
			"/name [número] <texto> — Nombrar sesión\n" +
			"/current — Mostrar sesión activa\n" +
			"/history [n] — Mostrar últimos n mensajes\n" +
			"/bg — Mover la tarea en ejecución a segundo plano\n" +
			"/bg list [página] — Listar tareas en segundo plano\n" +
			"/bg history [página] — Ver conversaciones anteriores\n" +
			"/bg show <n> — Ver la pregunta y el último resultado\n" +
			"/bg allow|deny <n> — Responder a una solicitud de permiso\n" +
			"/bg stop <n> — Detener una tarea en segundo plano\n" +
			"/fg [n] — Elegir o recuperar una conversación",
	},
	MsgHelpAgentSection: {
		LangRussian: "**Настройки агента**\n/model [switch <name>] — Просмотр и смена модели\n/mode [name] — Просмотр и смена режима разрешений\n/provider [list|add|...] — Управление провайдерами API\n/memory [add|global|...] — Просмотр и изменение файлов памяти\n/allow <tool> — Заранее разрешить инструмент\n/lang [en|zh|...] — Просмотр и смена языка",
		LangEnglish: "**Agent Configuration**\n" +
			"/model [switch <name>] — View/switch model\n" +
			"/mode [name] — View/switch permission mode\n" +
			"/provider [list|add|...] — Manage API providers\n" +
			"/memory [add|global|...] — View/edit memory files\n" +
			"/allow <tool> — Pre-allow a tool\n" +
			"/lang [en|zh|...] — View/switch language",
		LangChinese: "**Agent 配置**\n" +
			"/model [switch <名称>] — 查看/切换模型\n" +
			"/mode [名称] — 查看/切换权限模式\n" +
			"/provider [list|add|...] — 管理 API Provider\n" +
			"/memory [add|global|...] — 查看/编辑记忆文件\n" +
			"/allow <工具名> — 预授权工具\n" +
			"/lang [en|zh|...] — 查看/切换语言",
		LangTraditionalChinese: "**Agent 配置**\n" +
			"/model [switch <名稱>] — 查看/切換模型\n" +
			"/mode [名稱] — 查看/切換權限模式\n" +
			"/provider [list|add|...] — 管理 API Provider\n" +
			"/memory [add|global|...] — 查看/編輯記憶檔案\n" +
			"/allow <工具名> — 預授權工具\n" +
			"/lang [en|zh|...] — 查看/切換語言",
		LangJapanese: "**エージェント設定**\n" +
			"/model [switch <名前>] — モデルの表示/切り替え\n" +
			"/mode [名前] — 権限モードの表示/切り替え\n" +
			"/provider [list|add|...] — API プロバイダ管理\n" +
			"/memory [add|global|...] — メモリの表示/編集\n" +
			"/allow <ツール名> — ツールを事前許可\n" +
			"/lang [en|zh|...] — 言語の表示/切り替え",
		LangSpanish: "**Configuración del agente**\n" +
			"/model [switch <nombre>] — Ver/cambiar modelo\n" +
			"/mode [nombre] — Ver/cambiar modo de permisos\n" +
			"/provider [list|add|...] — Gestionar proveedores\n" +
			"/memory [add|global|...] — Ver/editar memoria\n" +
			"/allow <herramienta> — Pre-autorizar herramienta\n" +
			"/lang [en|zh|...] — Ver/cambiar idioma",
	},
	MsgHelpToolsSection: {
		LangRussian: "**Инструменты и автоматизация**\n/shell <command> — Выполнить команду оболочки (сокращение: !)\n/show <ref> — Показать файл, каталог или фрагмент по ссылке\n/dir [path|reset] — Просмотр, смена или сброс рабочего каталога\n/cron [add|list|exec|del|...] — Задачи по расписанию\n/timer [add|list|del|...] — Разовые таймеры\n/commands [add|del] — Пользовательские команды\n/alias [add|del] — Псевдонимы команд\n/skills — Список навыков агента\n/compress — Сжать контекст\n/stop — Остановить выполнение",
		LangEnglish: "**Tools & Automation**\n" +
			"/shell <command> — Run a shell command (! shortcut)\n" +
			"/show <ref> — View file / directory / snippet by reference\n" +
			"/dir [path|reset] — Show, switch, or reset work directory\n" +
			"/cron [add|list|exec|del|...] — Scheduled tasks\n" +
			"/timer [add|list|del|...] — One-shot timers\n" +
			"/commands [add|del] — Custom commands\n" +
			"/alias [add|del] — Command aliases\n" +
			"/skills — List agent skills\n" +
			"/compress — Compress context\n" +
			"/goal [set|edit|show|pause|resume|clear|budget] — Manage native goals\n" +
			"/stop — Stop current execution",
		LangChinese: "**工具与自动化**\n" +
			"/shell <命令> — 执行 Shell 命令（!快捷方式）\n" +
			"/show <引用> — 按引用查看文件、目录或代码片段\n" +
			"/dir [路径|reset] — 查看、切换或重置工作目录\n" +
			"/cron [add|list|exec|del|...] — 定时任务\n" +
			"/timer [add|list|del|...] — 一次性定时器\n" +
			"/commands [add|del] — 自定义命令\n" +
			"/alias [add|del] — 命令别名\n" +
			"/skills — 列出 Agent Skills\n" +
			"/compress — 压缩上下文\n" +
			"/goal [set|edit|show|pause|resume|clear|budget] — 管理原生 Goal\n" +
			"/stop — 停止当前执行",
		LangTraditionalChinese: "**工具與自動化**\n" +
			"/shell <命令> — 執行 Shell 命令（!快捷方式）\n" +
			"/show <引用> — 按引用查看檔案、目錄或程式碼片段\n" +
			"/dir [路徑|reset] — 查看、切換或重置工作目錄\n" +
			"/cron [add|list|exec|del|...] — 定時任務\n" +
			"/timer [add|list|del|...] — 一次性定時器\n" +
			"/commands [add|del] — 自訂命令\n" +
			"/alias [add|del] — 命令別名\n" +
			"/skills — 列出 Agent Skills\n" +
			"/compress — 壓縮上下文\n" +
			"/goal [set|edit|show|pause|resume|clear|budget] — 管理原生 Goal\n" +
			"/stop — 停止當前執行",
		LangJapanese: "**ツール・自動化**\n" +
			"/shell <コマンド> — シェルコマンド実行（!ショートカット）\n" +
			"/show <参照> — ファイル/ディレクトリ/スニペットを参照で表示\n" +
			"/dir [パス|reset] — 作業ディレクトリの表示/切り替え/リセット\n" +
			"/cron [add|list|exec|del|...] — スケジュールタスク\n" +
			"/timer [add|list|del|...] — ワンショットタイマー\n" +
			"/commands [add|del] — カスタムコマンド\n" +
			"/alias [add|del] — コマンドエイリアス\n" +
			"/skills — エージェントスキル一覧\n" +
			"/compress — コンテキスト圧縮\n" +
			"/goal [set|edit|show|pause|resume|clear|budget] — ネイティブ Goal の管理\n" +
			"/stop — 現在の実行を停止",
		LangSpanish: "**Herramientas y automatización**\n" +
			"/shell <comando> — Ejecutar comando shell (! atajo)\n" +
			"/show <ref> — Ver archivo/directorio/fragmento por referencia\n" +
			"/dir [ruta|reset] — Ver, cambiar o restablecer directorio de trabajo\n" +
			"/cron [add|list|exec|del|...] — Tareas programadas\n" +
			"/timer [add|list|del|...] — Temporizadores de uso único\n" +
			"/commands [add|del] — Comandos personalizados\n" +
			"/alias [add|del] — Alias de comandos\n" +
			"/skills — Listar skills del agente\n" +
			"/compress — Comprimir contexto\n" +
			"/goal [set|edit|show|pause|resume|clear|budget] — Gestionar objetivos nativos\n" +
			"/stop — Detener ejecución actual",
	},
	MsgHelpSystemSection: {
		LangRussian: "**Система**\n/config [get|set|reload] — Настройки во время работы\n/doctor — Диагностика системы\n/usage — Использование квот аккаунта и модели\n/whoami — Показать ваш ID пользователя\n/upgrade — Проверить обновления\n/restart — Перезапустить службу\n/status — Состояние системы\n/version — Показать версию",
		LangEnglish: "**System**\n" +
			"/config [get|set|reload] — Runtime configuration\n" +
			"/doctor — System diagnostics\n" +
			"/usage — Account/model quota usage\n" +
			"/whoami — Show your User ID\n" +
			"/upgrade — Check for updates\n" +
			"/restart — Restart service\n" +
			"/status — System status\n" +
			"/version — Show version",
		LangChinese: "**系统**\n" +
			"/config [get|set|reload] — 运行时配置\n" +
			"/doctor — 系统诊断\n" +
			"/usage — 账号/模型限额\n" +
			"/whoami — 查看你的 User ID\n" +
			"/upgrade — 检查更新\n" +
			"/restart — 重启服务\n" +
			"/status — 系统状态\n" +
			"/version — 查看版本",
		LangTraditionalChinese: "**系統**\n" +
			"/config [get|set|reload] — 執行階段配置\n" +
			"/doctor — 系統診斷\n" +
			"/usage — 帳號/模型限額\n" +
			"/whoami — 查看你的 User ID\n" +
			"/upgrade — 檢查更新\n" +
			"/restart — 重啟服務\n" +
			"/status — 系統狀態\n" +
			"/version — 查看版本",
		LangJapanese: "**システム**\n" +
			"/config [get|set|reload] — ランタイム設定\n" +
			"/doctor — システム診断\n" +
			"/usage — アカウント/モデル使用量\n" +
			"/whoami — User ID を表示\n" +
			"/upgrade — アップデート確認\n" +
			"/restart — サービス再起動\n" +
			"/status — システム状態\n" +
			"/version — バージョン表示",
		LangSpanish: "**Sistema**\n" +
			"/config [get|set|reload] — Configuración\n" +
			"/doctor — Diagnósticos del sistema\n" +
			"/usage — Uso de cuota de cuenta/modelo\n" +
			"/whoami — Mostrar tu User ID\n" +
			"/upgrade — Buscar actualizaciones\n" +
			"/restart — Reiniciar servicio\n" +
			"/status — Estado del sistema\n" +
			"/version — Mostrar versión",
	},
	MsgHelpTip: {
		LangRussian:            "Подсказка: команды можно сокращать, например /pro l = /provider list",
		LangEnglish:            "Tip: Commands support prefix matching, e.g. /pro l = /provider list",
		LangChinese:            "提示：命令支持前缀匹配，如 /pro l = /provider list",
		LangTraditionalChinese: "提示：命令支持前綴匹配，如 /pro l = /provider list",
		LangJapanese:           "ヒント：コマンドはプレフィックスマッチに対応、例: /pro l = /provider list",
		LangSpanish:            "Consejo: Los comandos admiten coincidencia por prefijo, ej. /pro l = /provider list",
	},
	MsgListTitle: {
		LangRussian:            "**Сессии %s** (%d)\n\n",
		LangEnglish:            "**%s Sessions** (%d)\n\n",
		LangChinese:            "**%s 会话列表** (%d)\n\n",
		LangTraditionalChinese: "**%s 會話列表** (%d)\n\n",
		LangJapanese:           "**%s セッション** (%d)\n\n",
		LangSpanish:            "**Sesiones de %s** (%d)\n\n",
	},
	MsgListTitlePaged: {
		LangRussian:            "**Сессии %s** (%d) · Страница %d/%d\n\n",
		LangEnglish:            "**%s Sessions** (%d) · Page %d/%d\n\n",
		LangChinese:            "**%s 会话列表** (%d) · 第 %d/%d 页\n\n",
		LangTraditionalChinese: "**%s 會話列表** (%d) · 第 %d/%d 頁\n\n",
		LangJapanese:           "**%s セッション** (%d) · %d/%d ページ\n\n",
		LangSpanish:            "**Sesiones de %s** (%d) · Página %d/%d\n\n",
	},
	MsgListEmpty: {
		LangRussian:            "Для этого проекта сессии не найдены.",
		LangEnglish:            "No sessions found for this project.",
		LangChinese:            "未找到此项目的会话。",
		LangTraditionalChinese: "未找到此項目的會話。",
		LangJapanese:           "このプロジェクトのセッションが見つかりません。",
		LangSpanish:            "No se encontraron sesiones para este proyecto.",
	},
	MsgListMore: {
		LangRussian:            "\n... ещё: %d\n",
		LangEnglish:            "\n... and %d more\n",
		LangChinese:            "\n... 还有 %d 条\n",
		LangTraditionalChinese: "\n... 還有 %d 條\n",
		LangJapanese:           "\n... 他 %d 件\n",
		LangSpanish:            "\n... y %d más\n",
	},
	MsgListPageHint: {
		LangRussian:            "\n\nСтраница %d/%d \n\n`/list <page>` — другие страницы\n",
		LangEnglish:            "\n\nPage %d/%d \n\n`/list <page>` for more\n",
		LangChinese:            "\n\n第 %d/%d 页 \n\n`/list <页码>` 翻页\n",
		LangTraditionalChinese: "\n\n第 %d/%d 頁 \n\n`/list <頁碼>` 翻頁\n",
		LangJapanese:           "\n\n%d/%d ページ \n\n`/list <ページ>` で移動\n",
		LangSpanish:            "\n\nPágina %d/%d \n\n`/list <página>` para más\n",
	},
	MsgListSwitchHint: {
		LangRussian:            "\n`/switch <number>` — переключиться на сессию",
		LangEnglish:            "\n`/switch <number>` to switch session",
		LangChinese:            "\n`/switch <序号>` 切换会话",
		LangTraditionalChinese: "\n`/switch <序號>` 切換會話",
		LangJapanese:           "\n`/switch <番号>` でセッション切替",
		LangSpanish:            "\n`/switch <número>` para cambiar sesión",
	},
	MsgListError: {
		LangRussian:            "❌ Не удалось получить список сессий: %v",
		LangEnglish:            "❌ Failed to list sessions: %v",
		LangChinese:            "❌ 获取会话列表失败: %v",
		LangTraditionalChinese: "❌ 取得會話列表失敗: %v",
		LangJapanese:           "❌ セッション一覧の取得に失敗しました: %v",
		LangSpanish:            "❌ Error al listar sesiones: %v",
	},
	MsgHistoryEmpty: {
		LangRussian:            "В текущей сессии нет истории.",
		LangEnglish:            "No history in current session.",
		LangChinese:            "当前会话暂无历史消息。",
		LangTraditionalChinese: "當前會話暫無歷史訊息。",
		LangJapanese:           "現在のセッションに履歴がありません。",
		LangSpanish:            "No hay historial en la sesión actual.",
	},
	MsgHistoryReadFailed: {
		LangRussian:            "Не удалось прочитать историю сессии.",
		LangEnglish:            "Failed to read session history.",
		LangChinese:            "读取会话历史失败。",
		LangTraditionalChinese: "讀取會話歷史失敗。",
		LangJapanese:           "セッション履歴の読み取りに失敗しました。",
		LangSpanish:            "No se pudo leer el historial de la sesión.",
	},
	MsgNameUsage: {
		LangRussian:            "Использование:\n`/name <text>` — назвать текущую сессию\n`/name <number> <text>` — назвать сессию по номеру в списке",
		LangEnglish:            "Usage:\n`/name <text>` — name the current session\n`/name <number> <text>` — name a session by list number",
		LangChinese:            "用法：\n`/name <名称>` — 命名当前会话\n`/name <序号> <名称>` — 按列表序号命名会话",
		LangTraditionalChinese: "用法：\n`/name <名稱>` — 命名當前會話\n`/name <序號> <名稱>` — 按列表序號命名會話",
		LangJapanese:           "使い方：\n`/name <名前>` — 現在のセッションに名前を付ける\n`/name <番号> <名前>` — リスト番号でセッションに名前を付ける",
		LangSpanish:            "Uso:\n`/name <texto>` — nombrar la sesión actual\n`/name <número> <texto>` — nombrar una sesión por número de lista",
	},
	MsgNameSet: {
		LangRussian:            "✅ Сессия названа: **%s** (%s)",
		LangEnglish:            "✅ Session named: **%s** (%s)",
		LangChinese:            "✅ 会话已命名：**%s** (%s)",
		LangTraditionalChinese: "✅ 會話已命名：**%s** (%s)",
		LangJapanese:           "✅ セッション名設定：**%s** (%s)",
		LangSpanish:            "✅ Sesión nombrada: **%s** (%s)",
	},
	MsgNameNoSession: {
		LangRussian:            "❌ Нет активной сессии. Сначала отправьте сообщение или переключитесь на сессию.",
		LangEnglish:            "❌ No active session. Send a message first or switch to a session.",
		LangChinese:            "❌ 没有活跃会话，请先发送消息或切换到一个会话。",
		LangTraditionalChinese: "❌ 沒有活躍會話，請先傳送訊息或切換到一個會話。",
		LangJapanese:           "❌ アクティブなセッションがありません。メッセージを送信するかセッションに切り替えてください。",
		LangSpanish:            "❌ No hay sesión activa. Envía un mensaje primero o cambia a una sesión.",
	},
	MsgCCSwitchAmbiguousProvider: {
		LangRussian:            "неоднозначное имя провайдера cc-switch %q: найдено несколько исходных провайдеров",
		LangEnglish:            "ambiguous cc-switch provider name %q: multiple source providers match",
		LangChinese:            "cc-switch 中的服务商名称 %q 不明确：存在多个同名来源服务商",
		LangTraditionalChinese: "cc-switch 中的服務商名稱 %q 不明確：存在多個同名來源服務商",
		LangJapanese:           "cc-switch のプロバイダー名 %q が曖昧です：同名のプロバイダーが複数存在します",
		LangSpanish:            "El nombre del proveedor de cc-switch %q es ambiguo: coinciden varios proveedores de origen",
	},
	MsgProviderNotSupported: {
		LangRussian:            "Этот агент не поддерживает смену провайдера.",
		LangEnglish:            "This agent does not support provider switching.",
		LangChinese:            "当前 Agent 不支持 Provider 切换。",
		LangTraditionalChinese: "當前 Agent 不支援 Provider 切換。",
		LangJapanese:           "このエージェントはプロバイダの切り替えをサポートしていません。",
		LangSpanish:            "Este agente no soporta el cambio de proveedor.",
	},
	MsgProviderNone: {
		LangRussian:            "Провайдер не настроен. Используется окружение агента по умолчанию.\n\nДобавьте провайдеров в `config.toml` или через `cc-connect provider add`.",
		LangEnglish:            "No provider configured. Using agent's default environment.\n\nAdd providers in `config.toml` or via `cc-connect provider add`.",
		LangChinese:            "未配置 Provider，使用 Agent 默认环境。\n\n可在 `config.toml` 中添加或使用 `cc-connect provider add` 命令。",
		LangTraditionalChinese: "未配置 Provider，使用 Agent 預設環境。\n\n可在 `config.toml` 中新增或使用 `cc-connect provider add` 命令。",
		LangJapanese:           "プロバイダが設定されていません。エージェントのデフォルト環境を使用します。\n\n`config.toml` または `cc-connect provider add` でプロバイダを追加してください。",
		LangSpanish:            "No hay proveedor configurado. Usando el entorno predeterminado del agente.\n\nAgregue proveedores en `config.toml` o mediante `cc-connect provider add`.",
	},
	MsgProviderCurrent: {
		LangRussian:            "📡 Активный провайдер: **%s**\n\n`/provider list` — список провайдеров, `/provider switch <name>` — переключение.",
		LangEnglish:            "📡 Active provider: **%s**\n\nUse `/provider list` to see all, `/provider switch <name>` to switch.",
		LangChinese:            "📡 当前 Provider: **%s**\n\n使用 `/provider list` 查看全部，`/provider switch <名称>` 切换。",
		LangTraditionalChinese: "📡 當前 Provider: **%s**\n\n使用 `/provider list` 查看全部，`/provider switch <名稱>` 切換。",
		LangJapanese:           "📡 現在のプロバイダ: **%s**\n\n`/provider list` で一覧、`/provider switch <名前>` で切り替え。",
		LangSpanish:            "📡 Proveedor activo: **%s**\n\nUse `/provider list` para ver todos, `/provider switch <nombre>` para cambiar.",
	},
	MsgProviderListTitle: {
		LangRussian:            "📡 Провайдеры\n\n",
		LangEnglish:            "📡 Providers\n\n",
		LangChinese:            "📡 Provider 列表\n\n",
		LangTraditionalChinese: "📡 Provider 列表\n\n",
		LangJapanese:           "📡 プロバイダ一覧\n\n",
		LangSpanish:            "📡 Proveedores\n\n",
	},
	MsgProviderListEmpty: {
		LangRussian:            "Провайдеры не настроены.\n\nДобавьте их в `config.toml` или через `cc-connect provider add`.",
		LangEnglish:            "No providers configured.\n\nAdd providers in `config.toml` or via `cc-connect provider add`.",
		LangChinese:            "未配置 Provider。\n\n可在 `config.toml` 中添加或使用 `cc-connect provider add` 命令。",
		LangTraditionalChinese: "未配置 Provider。\n\n可在 `config.toml` 中新增或使用 `cc-connect provider add` 命令。",
		LangJapanese:           "プロバイダが設定されていません。\n\n`config.toml` または `cc-connect provider add` で追加してください。",
		LangSpanish:            "No hay proveedores configurados.\n\nAgregue proveedores en `config.toml` o mediante `cc-connect provider add`.",
	},
	MsgProviderSwitchHint: {
		LangRussian:            "`/provider switch <name>` — переключить | `/provider clear` — сбросить",
		LangEnglish:            "`/provider switch <name>` to switch | `/provider clear` to reset",
		LangChinese:            "`/provider switch <名称>` 切换 | `/provider clear` 清除",
		LangTraditionalChinese: "`/provider switch <名稱>` 切換 | `/provider clear` 清除",
		LangJapanese:           "`/provider switch <名前>` で切り替え | `/provider clear` でリセット",
		LangSpanish:            "`/provider switch <nombre>` para cambiar | `/provider clear` para restablecer",
	},
	MsgProviderNotFound: {
		LangRussian:            "❌ Провайдер %q не найден. Используйте `/provider list`, чтобы увидеть доступных провайдеров.",
		LangEnglish:            "❌ Provider %q not found. Use `/provider list` to see available providers.",
		LangChinese:            "❌ 未找到 Provider %q。使用 `/provider list` 查看可用列表。",
		LangTraditionalChinese: "❌ 未找到 Provider %q。使用 `/provider list` 查看可用列表。",
		LangJapanese:           "❌ プロバイダ %q が見つかりません。`/provider list` で一覧を確認してください。",
		LangSpanish:            "❌ Proveedor %q no encontrado. Use `/provider list` para ver los disponibles.",
	},
	MsgProviderSwitched: {
		LangRussian:            "✅ Выбран провайдер **%s**. Он будет использоваться в новых сессиях.",
		LangEnglish:            "✅ Provider switched to **%s**. New sessions will use this provider.",
		LangChinese:            "✅ Provider 已切换为 **%s**，新会话将使用此 Provider。",
		LangTraditionalChinese: "✅ Provider 已切換為 **%s**，新會話將使用此 Provider。",
		LangJapanese:           "✅ プロバイダを **%s** に切り替えました。新しいセッションで使用されます。",
		LangSpanish:            "✅ Proveedor cambiado a **%s**. Las nuevas sesiones usarán este proveedor.",
	},
	MsgProviderCleared: {
		LangRussian:            "✅ Провайдер сброшен. Новые сессии будут использовать провайдера по умолчанию.",
		LangEnglish:            "✅ Provider cleared. New sessions will use the default provider.",
		LangChinese:            "✅ Provider 已清除，新会话将使用默认 Provider。",
		LangTraditionalChinese: "✅ Provider 已清除，新會話將使用預設 Provider。",
		LangJapanese:           "✅ プロバイダをクリアしました。新しいセッションではデフォルトのプロバイダが使用されます。",
		LangSpanish:            "✅ Proveedor eliminado. Las nuevas sesiones usarán el proveedor predeterminado.",
	},
	MsgProviderAdded: {
		LangRussian:            "✅ Провайдер **%s** добавлен.\n\nДля активации используйте `/provider switch %s`.",
		LangEnglish:            "✅ Provider **%s** added.\n\nUse `/provider switch %s` to activate.",
		LangChinese:            "✅ Provider **%s** 已添加。\n\n使用 `/provider switch %s` 激活。",
		LangTraditionalChinese: "✅ Provider **%s** 已新增。\n\n使用 `/provider switch %s` 啟用。",
		LangJapanese:           "✅ プロバイダ **%s** を追加しました。\n\n`/provider switch %s` で有効化してください。",
		LangSpanish:            "✅ Proveedor **%s** agregado.\n\nUse `/provider switch %s` para activarlo.",
	},
	MsgProviderAddUsage: {
		LangRussian: "Использование:\n\n`/provider add <name> <api_key> [base_url] [model]`\n\nИли JSON:\n`/provider add {\"name\":\"relay\",\"api_key\":\"sk-xxx\",\"base_url\":\"https://...\",\"model\":\"...\"}`",
		LangEnglish: "Usage:\n\n" +
			"`/provider add <name> <api_key> [base_url] [model]`\n\n" +
			"Or JSON:\n" +
			"`/provider add {\"name\":\"relay\",\"api_key\":\"sk-xxx\",\"base_url\":\"https://...\",\"model\":\"...\"}`",
		LangChinese: "用法:\n\n" +
			"`/provider add <名称> <api_key> [base_url] [model]`\n\n" +
			"或 JSON:\n" +
			"`/provider add {\"name\":\"relay\",\"api_key\":\"sk-xxx\",\"base_url\":\"https://...\",\"model\":\"...\"}`",
		LangTraditionalChinese: "用法:\n\n" +
			"`/provider add <名稱> <api_key> [base_url] [model]`\n\n" +
			"或 JSON:\n" +
			"`/provider add {\"name\":\"relay\",\"api_key\":\"sk-xxx\",\"base_url\":\"https://...\",\"model\":\"...\"}`",
		LangJapanese: "使い方:\n\n" +
			"`/provider add <名前> <api_key> [base_url] [model]`\n\n" +
			"または JSON:\n" +
			"`/provider add {\"name\":\"relay\",\"api_key\":\"sk-xxx\",\"base_url\":\"https://...\",\"model\":\"...\"}`",
		LangSpanish: "Uso:\n\n" +
			"`/provider add <nombre> <api_key> [base_url] [model]`\n\n" +
			"O JSON:\n" +
			"`/provider add {\"name\":\"relay\",\"api_key\":\"sk-xxx\",\"base_url\":\"https://...\",\"model\":\"...\"}`",
	},
	MsgProviderAddFailed: {
		LangRussian:            "❌ Не удалось добавить провайдера: %v",
		LangEnglish:            "❌ Failed to add provider: %v",
		LangChinese:            "❌ 添加 Provider 失败: %v",
		LangTraditionalChinese: "❌ 新增 Provider 失敗: %v",
		LangJapanese:           "❌ プロバイダの追加に失敗しました: %v",
		LangSpanish:            "❌ Error al agregar proveedor: %v",
	},
	MsgProviderRemoved: {
		LangRussian:            "✅ Провайдер **%s** удалён.",
		LangEnglish:            "✅ Provider **%s** removed.",
		LangChinese:            "✅ Provider **%s** 已移除。",
		LangTraditionalChinese: "✅ Provider **%s** 已移除。",
		LangJapanese:           "✅ プロバイダ **%s** を削除しました。",
		LangSpanish:            "✅ Proveedor **%s** eliminado.",
	},
	MsgProviderRemoveFailed: {
		LangRussian:            "❌ Не удалось удалить провайдера: %v",
		LangEnglish:            "❌ Failed to remove provider: %v",
		LangChinese:            "❌ 移除 Provider 失败: %v",
		LangTraditionalChinese: "❌ 移除 Provider 失敗: %v",
		LangJapanese:           "❌ プロバイダの削除に失敗しました: %v",
		LangSpanish:            "❌ Error al eliminar proveedor: %v",
	},
	MsgCardTitleProviderAdd: {
		LangRussian: "Добавить провайдера",
		LangEnglish: "Add Provider", LangChinese: "添加服务商", LangTraditionalChinese: "新增服務商",
		LangJapanese: "プロバイダーを追加", LangSpanish: "Añadir proveedor",
	},
	MsgProviderAddPickHint: {
		LangRussian:            "Выберите провайдера ниже или **Другой** для ручного ввода.\nЗатем отправьте API-ключ для завершения настройки.",
		LangEnglish:            "Pick a provider below, or choose **Other** to enter manually.\nAfter selecting, send your API key to complete.",
		LangChinese:            "选择一个服务商，或选择 **自定义** 手动填写。\n选择后，请发送你的 API Key 来完成添加。",
		LangTraditionalChinese: "選擇一個服務商，或選擇 **自訂** 手動填寫。\n選擇後，請傳送你的 API Key 來完成新增。",
		LangJapanese:           "プロバイダーを選択するか、**その他** を選んで手動入力してください。\n選択後、API キーを送信して完了します。",
		LangSpanish:            "Elige un proveedor o selecciona **Otro** para ingresar manualmente.\nDespués de seleccionar, envía tu API Key para completar.",
	},
	MsgProviderAddOther: {
		LangRussian: "Другой (вручную)",
		LangEnglish: "Other (manual)", LangChinese: "自定义 (手动)", LangTraditionalChinese: "自訂 (手動)",
		LangJapanese: "その他 (手動)", LangSpanish: "Otro (manual)",
	},
	MsgProviderAddApiKeyPrompt: {
		LangRussian:            "✅ Выбран **%s**.\n\nОтправьте **API-ключ** этого провайдера.\nФормат: только ключ, например `sk-xxxxxxxx`",
		LangEnglish:            "✅ Selected **%s**.\n\nPlease send your **API Key** for this provider.\nFormat: just the key, e.g. `sk-xxxxxxxx`",
		LangChinese:            "✅ 已选择 **%s**。\n\n请发送你的 **API Key**。\n格式：直接发送密钥即可，如 `sk-xxxxxxxx`",
		LangTraditionalChinese: "✅ 已選擇 **%s**。\n\n請傳送你的 **API Key**。\n格式：直接傳送金鑰即可，如 `sk-xxxxxxxx`",
		LangJapanese:           "✅ **%s** を選択しました。\n\n**API キー** を送信してください。\n形式: キーをそのまま送信（例: `sk-xxxxxxxx`）",
		LangSpanish:            "✅ Seleccionado **%s**.\n\nPor favor envía tu **API Key** para este proveedor.\nFormato: solo la clave, por ejemplo `sk-xxxxxxxx`",
	},
	MsgProviderAddInviteHint: {
		LangRussian:            "🔑 Нет ключа? Зарегистрируйтесь здесь: %s",
		LangEnglish:            "🔑 Don't have a key? Register here: %s",
		LangChinese:            "🔑 还没有 Key？点击注册获取：%s",
		LangTraditionalChinese: "🔑 還沒有 Key？點擊註冊取得：%s",
		LangJapanese:           "🔑 キーをお持ちでない場合はこちらから登録: %s",
		LangSpanish:            "🔑 ¿No tienes una clave? Regístrate aquí: %s",
	},
	MsgProviderLinkGlobal: {
		LangRussian: "Подключить существующего провайдера",
		LangEnglish: "Link existing provider", LangChinese: "关联已有服务商", LangTraditionalChinese: "關聯已有服務商",
		LangJapanese: "既存プロバイダーをリンク", LangSpanish: "Vincular proveedor existente",
	},
	MsgProviderLinked: {
		LangRussian:            "✅ Провайдер **%s** подключён к этому проекту.",
		LangEnglish:            "✅ Provider **%s** linked to this project.",
		LangChinese:            "✅ 已关联服务商 **%s** 到当前项目。",
		LangTraditionalChinese: "✅ 已關聯服務商 **%s** 到目前專案。",
		LangJapanese:           "✅ プロバイダー **%s** をこのプロジェクトにリンクしました。",
		LangSpanish:            "✅ Proveedor **%s** vinculado a este proyecto.",
	},
	MsgVoiceNotEnabled: {
		LangRussian:            "🎙 Голосовые сообщения не включены. Настройте `[speech]` в config.toml.",
		LangEnglish:            "🎙 Voice messages are not enabled. Please configure `[speech]` in config.toml.",
		LangChinese:            "🎙 语音消息未启用，请在 config.toml 中配置 `[speech]` 部分。",
		LangTraditionalChinese: "🎙 語音訊息未啟用，請在 config.toml 中配置 `[speech]` 部分。",
		LangJapanese:           "🎙 音声メッセージは有効になっていません。config.toml で `[speech]` を設定してください。",
		LangSpanish:            "🎙 Los mensajes de voz no están habilitados. Configure `[speech]` en config.toml.",
	},
	MsgVoiceUsingPlatformRecognition: {
		LangRussian:            "⚠️ Расшифровка речи не настроена, используется встроенное распознавание %s",
		LangEnglish:            "⚠️ Voice transcription not configured, using %s built-in recognition",
		LangChinese:            "⚠️ 未配置语音转录，使用 %s 内置语音识别",
		LangTraditionalChinese: "⚠️ 未配置語音轉錄，使用 %s 內置語音識別",
		LangJapanese:           "⚠️ 音声転写が設定されていないため、%s の組み込み認識を使用",
		LangSpanish:            "⚠️ Transcripción de voz no configurada, usando reconocimiento integrado de %s",
	},
	MsgVoiceNoFFmpeg: {
		LangRussian:            "🎙 Для преобразования формата голосовых сообщений нужен `ffmpeg`. Установите ffmpeg.",
		LangEnglish:            "🎙 Voice message requires `ffmpeg` for format conversion. Please install ffmpeg.",
		LangChinese:            "🎙 语音消息需要 `ffmpeg` 进行格式转换，请安装 ffmpeg。",
		LangTraditionalChinese: "🎙 語音訊息需要 `ffmpeg` 進行格式轉換，請安裝 ffmpeg。",
		LangJapanese:           "🎙 音声メッセージのフォーマット変換に `ffmpeg` が必要です。ffmpeg をインストールしてください。",
		LangSpanish:            "🎙 Los mensajes de voz requieren `ffmpeg` para la conversión de formato. Instale ffmpeg.",
	},
	MsgVoiceTranscribing: {
		LangRussian:            "🎙 Расшифровываю голосовое сообщение...",
		LangEnglish:            "🎙 Transcribing voice message...",
		LangChinese:            "🎙 正在转录语音消息...",
		LangTraditionalChinese: "🎙 正在轉錄語音訊息...",
		LangJapanese:           "🎙 音声メッセージを文字起こし中...",
		LangSpanish:            "🎙 Transcribiendo mensaje de voz...",
	},
	MsgVoiceTranscribed: {
		LangRussian:            "🎙 [Голосовое сообщение] %s",
		LangEnglish:            "🎙 [Voice] %s",
		LangChinese:            "🎙 [语音] %s",
		LangTraditionalChinese: "🎙 [語音] %s",
		LangJapanese:           "🎙 [音声] %s",
		LangSpanish:            "🎙 [Voz] %s",
	},
	MsgVoiceTranscribeFailed: {
		LangRussian:            "🎙 Не удалось распознать речь: %v",
		LangEnglish:            "🎙 Voice transcription failed: %v",
		LangChinese:            "🎙 语音转文字失败: %v",
		LangTraditionalChinese: "🎙 語音轉文字失敗: %v",
		LangJapanese:           "🎙 音声の文字起こしに失敗しました: %v",
		LangSpanish:            "🎙 Error en la transcripción de voz: %v",
	},
	MsgVoiceEmpty: {
		LangRussian:            "🎙 Голосовое сообщение пустое или речь не удалось распознать.",
		LangEnglish:            "🎙 Voice message was empty or could not be recognized.",
		LangChinese:            "🎙 语音消息为空或无法识别。",
		LangTraditionalChinese: "🎙 語音訊息為空或無法識別。",
		LangJapanese:           "🎙 音声メッセージが空か、認識できませんでした。",
		LangSpanish:            "🎙 El mensaje de voz estaba vacío o no se pudo reconocer.",
	},
	MsgTTSNotEnabled: {
		LangRussian:            "Озвучивание (TTS) не включено. Настройте `[tts]` в config.toml.",
		LangEnglish:            "TTS is not enabled. Please configure `[tts]` in config.toml.",
		LangChinese:            "TTS 未启用，请在 config.toml 中配置 `[tts]` 部分。",
		LangTraditionalChinese: "TTS 未啟用，請在 config.toml 中配置 `[tts]` 部分。",
		LangJapanese:           "TTS は有効になっていません。config.toml で `[tts]` を設定してください。",
		LangSpanish:            "TTS no está habilitado. Configure `[tts]` en config.toml.",
	},
	MsgTTSStatus: {
		LangRussian:            "Состояние TTS: enabled=true, mode=%s, provider=%s",
		LangEnglish:            "TTS status: enabled=true, mode=%s, provider=%s",
		LangChinese:            "TTS 状态：enabled=true，mode=%s，provider=%s",
		LangTraditionalChinese: "TTS 狀態：enabled=true，mode=%s，provider=%s",
		LangJapanese:           "TTS 状態: enabled=true, mode=%s, provider=%s",
		LangSpanish:            "Estado TTS: enabled=true, mode=%s, provider=%s",
	},
	MsgTTSSwitched: {
		LangRussian:            "Режим TTS изменён на: %s",
		LangEnglish:            "TTS mode switched to: %s",
		LangChinese:            "TTS 已切换为 %s 模式",
		LangTraditionalChinese: "TTS 已切換為 %s 模式",
		LangJapanese:           "TTS モードを %s に切り替えました",
		LangSpanish:            "Modo TTS cambiado a: %s",
	},
	MsgTTSUsage: {
		LangRussian:            "Использование: /tts [always|voice_only]",
		LangEnglish:            "Usage: /tts [always|voice_only]",
		LangChinese:            "用法：/tts [always|voice_only]",
		LangTraditionalChinese: "用法：/tts [always|voice_only]",
		LangJapanese:           "使い方: /tts [always|voice_only]",
		LangSpanish:            "Uso: /tts [always|voice_only]",
	},
	MsgHeartbeatNotAvailable: {
		LangRussian:            "Периодический запуск агента (heartbeat) для этого проекта не настроен.",
		LangEnglish:            "Heartbeat is not configured for this project.",
		LangChinese:            "当前项目未配置心跳。",
		LangTraditionalChinese: "當前項目未配置心跳。",
		LangJapanese:           "このプロジェクトにはハートビートが設定されていません。",
		LangSpanish:            "El heartbeat no está configurado para este proyecto.",
	},
	MsgHeartbeatStatus: {
		LangRussian: "💓 Периодический запуск агента\n\nСостояние: %s\nИнтервал: %d мин\nТолько при простое: %s\nБез уведомлений: %s\nЗапусков: %d\nОшибок: %d\nПропущено (агент занят): %d\n%s",
		LangEnglish: "💓 Heartbeat Status\n\n" +
			"State: %s\n" +
			"Interval: %d min\n" +
			"Only when idle: %s\n" +
			"Silent: %s\n" +
			"Runs: %d\n" +
			"Errors: %d\n" +
			"Skipped (busy): %d\n" +
			"%s",
		LangChinese: "💓 心跳状态\n\n" +
			"状态: %s\n" +
			"间隔: %d 分钟\n" +
			"仅空闲时: %s\n" +
			"静默: %s\n" +
			"执行次数: %d\n" +
			"失败次数: %d\n" +
			"跳过 (忙碌): %d\n" +
			"%s",
		LangTraditionalChinese: "💓 心跳狀態\n\n" +
			"狀態: %s\n" +
			"間隔: %d 分鐘\n" +
			"僅空閒時: %s\n" +
			"靜默: %s\n" +
			"執行次數: %d\n" +
			"失敗次數: %d\n" +
			"跳過 (忙碌): %d\n" +
			"%s",
		LangJapanese: "💓 ハートビート状態\n\n" +
			"状態: %s\n" +
			"間隔: %d 分\n" +
			"アイドル時のみ: %s\n" +
			"サイレント: %s\n" +
			"実行回数: %d\n" +
			"エラー: %d\n" +
			"スキップ (ビジー): %d\n" +
			"%s",
		LangSpanish: "💓 Estado del Heartbeat\n\n" +
			"Estado: %s\n" +
			"Intervalo: %d min\n" +
			"Solo cuando inactivo: %s\n" +
			"Silencioso: %s\n" +
			"Ejecuciones: %d\n" +
			"Errores: %d\n" +
			"Omitidos (ocupado): %d\n" +
			"%s",
	},
	MsgHeartbeatPaused: {
		LangRussian:            "💓 Периодический запуск приостановлен.",
		LangEnglish:            "💓 Heartbeat paused.",
		LangChinese:            "💓 心跳已暂停。",
		LangTraditionalChinese: "💓 心跳已暫停。",
		LangJapanese:           "💓 ハートビートを一時停止しました。",
		LangSpanish:            "💓 Heartbeat pausado.",
	},
	MsgHeartbeatResumed: {
		LangRussian:            "💓 Периодический запуск возобновлён.",
		LangEnglish:            "💓 Heartbeat resumed.",
		LangChinese:            "💓 心跳已恢复。",
		LangTraditionalChinese: "💓 心跳已恢復。",
		LangJapanese:           "💓 ハートビートを再開しました。",
		LangSpanish:            "💓 Heartbeat reanudado.",
	},
	MsgHeartbeatInterval: {
		LangRussian:            "💓 Интервал периодического запуска изменён: %d мин.",
		LangEnglish:            "💓 Heartbeat interval changed to %d minutes.",
		LangChinese:            "💓 心跳间隔已调整为 %d 分钟。",
		LangTraditionalChinese: "💓 心跳間隔已調整為 %d 分鐘。",
		LangJapanese:           "💓 ハートビート間隔を %d 分に変更しました。",
		LangSpanish:            "💓 Intervalo del heartbeat cambiado a %d minutos.",
	},
	MsgHeartbeatTriggered: {
		LangRussian:            "💓 Периодическое задание запущено.",
		LangEnglish:            "💓 Heartbeat triggered.",
		LangChinese:            "💓 心跳已触发。",
		LangTraditionalChinese: "💓 心跳已觸發。",
		LangJapanese:           "💓 ハートビートをトリガーしました。",
		LangSpanish:            "💓 Heartbeat activado.",
	},
	MsgHeartbeatUsage: {
		LangRussian:            "Использование: /heartbeat [status|pause|resume|run|interval <mins>]",
		LangEnglish:            "Usage: /heartbeat [status|pause|resume|run|interval <mins>]",
		LangChinese:            "用法: /heartbeat [status|pause|resume|run|interval <分钟>]",
		LangTraditionalChinese: "用法: /heartbeat [status|pause|resume|run|interval <分鐘>]",
		LangJapanese:           "使い方: /heartbeat [status|pause|resume|run|interval <分>]",
		LangSpanish:            "Uso: /heartbeat [status|pause|resume|run|interval <minutos>]",
	},
	MsgHeartbeatInvalidMins: {
		LangRussian:            "Недопустимый интервал. Укажите положительное число минут.",
		LangEnglish:            "Invalid interval. Please provide a positive number of minutes.",
		LangChinese:            "无效的间隔。请输入正整数的分钟数。",
		LangTraditionalChinese: "無效的間隔。請輸入正整數的分鐘數。",
		LangJapanese:           "無効な間隔です。正の整数を分で指定してください。",
		LangSpanish:            "Intervalo inválido. Proporcione un número positivo de minutos.",
	},
	MsgCronNotAvailable: {
		LangRussian:            "Планировщик cron недоступен.",
		LangEnglish:            "Cron scheduler is not available.",
		LangChinese:            "定时任务调度器未启用。",
		LangTraditionalChinese: "定時任務調度器未啟用。",
		LangJapanese:           "スケジューラは利用できません。",
		LangSpanish:            "El programador de tareas no está disponible.",
	},
	MsgCronUsage: {
		LangRussian:            "Использование:\n/cron add <min> <hour> <day> <month> <weekday> <prompt>\n/cron list\n/cron exec <id>\n/cron del <id>\n/cron enable <id> · /cron disable <id>\n/cron mute <id> · /cron unmute <id>\n/cron setup — записать инструкции cc-connect в файл памяти агента",
		LangEnglish:            "Usage:\n/cron add <min> <hour> <day> <month> <weekday> <prompt>\n/cron list\n/cron exec <id>\n/cron del <id>\n/cron enable <id> · /cron disable <id>\n/cron mute <id> · /cron unmute <id>\n/cron setup — write cc-connect instructions to agent memory file",
		LangChinese:            "用法：\n/cron add <分> <时> <日> <月> <周> <任务描述>\n/cron list\n/cron exec <id> 立即执行\n/cron del <id>\n/cron enable <id> · /cron disable <id>\n/cron mute <id> · /cron unmute <id> 静音/取消静音\n/cron setup — 将 cc-connect 指令写入 agent 记忆文件",
		LangTraditionalChinese: "用法：\n/cron add <分> <時> <日> <月> <週> <任務描述>\n/cron list\n/cron exec <id> 立即執行\n/cron del <id>\n/cron enable <id> · /cron disable <id>\n/cron mute <id> · /cron unmute <id> 靜音/取消靜音\n/cron setup — 將 cc-connect 指令寫入 agent 記憶檔案",
		LangJapanese:           "使い方:\n/cron add <分> <時> <日> <月> <曜日> <タスク内容>\n/cron list\n/cron exec <id> 今すぐ実行\n/cron del <id>\n/cron enable <id> · /cron disable <id>\n/cron mute <id> · /cron unmute <id> ミュート/解除\n/cron setup — cc-connect の指示をエージェントのメモリファイルに書き込む",
		LangSpanish:            "Uso:\n/cron add <min> <hora> <día> <mes> <día_semana> <tarea>\n/cron list\n/cron exec <id>\n/cron del <id>\n/cron enable <id> · /cron disable <id>\n/cron mute <id> · /cron unmute <id>\n/cron setup — escribir las instrucciones de cc-connect en el archivo de memoria del agente",
	},
	MsgCronAddUsage: {
		LangRussian:            "Использование: /cron add <min> <hour> <day> <month> <weekday> <prompt>\nПример: /cron add 0 6 * * * Собери популярные проекты GitHub и пришли краткий обзор",
		LangEnglish:            "Usage: /cron add <min> <hour> <day> <month> <weekday> <prompt>\nExample: /cron add 0 6 * * * Collect GitHub trending data and send me a summary",
		LangChinese:            "用法：/cron add <分> <时> <日> <月> <周> <任务描述>\n示例：/cron add 0 6 * * * 收集 GitHub Trending 数据整理成简报发给我",
		LangTraditionalChinese: "用法：/cron add <分> <時> <日> <月> <週> <任務描述>\n範例：/cron add 0 6 * * * 收集 GitHub Trending 資料整理成簡報發給我",
		LangJapanese:           "使い方: /cron add <分> <時> <日> <月> <曜日> <タスク内容>\n例: /cron add 0 6 * * * GitHub Trending を収集してまとめを送って",
		LangSpanish:            "Uso: /cron add <min> <hora> <día> <mes> <día_semana> <tarea>\nEjemplo: /cron add 0 6 * * * Recopilar datos de GitHub Trending y enviarme un resumen",
	},
	MsgCronAdded: {
		LangRussian:            "✅ Задача cron создана\nID: `%s`\nРасписание: `%s`\nЗапрос: %s",
		LangEnglish:            "✅ Cron job created\nID: `%s`\nSchedule: `%s`\nPrompt: %s",
		LangChinese:            "✅ 定时任务已创建\nID: `%s`\n调度: `%s`\n内容: %s",
		LangTraditionalChinese: "✅ 定時任務已建立\nID: `%s`\n調度: `%s`\n內容: %s",
		LangJapanese:           "✅ スケジュールタスクを作成しました\nID: `%s`\nスケジュール: `%s`\n内容: %s",
		LangSpanish:            "✅ Tarea programada creada\nID: `%s`\nProgramación: `%s`\nContenido: %s",
	},
	MsgCronAddedExec: {
		LangRussian:            "✅ Задача cron для команды оболочки создана\nID: `%s`\nРасписание: `%s`\nКоманда: `%s`",
		LangEnglish:            "✅ Shell cron job created\nID: `%s`\nSchedule: `%s`\nCommand: `%s`",
		LangChinese:            "✅ Shell 定时任务已创建\nID: `%s`\n调度: `%s`\n命令: `%s`",
		LangTraditionalChinese: "✅ Shell 定時任務已建立\nID: `%s`\n調度: `%s`\n命令: `%s`",
		LangJapanese:           "✅ Shell スケジュールタスクを作成しました\nID: `%s`\nスケジュール: `%s`\nコマンド: `%s`",
		LangSpanish:            "✅ Tarea shell programada creada\nID: `%s`\nProgramación: `%s`\nComando: `%s`",
	},
	MsgCronAddExecUsage: {
		LangRussian:            "Использование: /cron addexec <min> <hour> <day> <month> <weekday> <shell command>\nПример: /cron addexec 0 6 * * * df -h",
		LangEnglish:            "Usage: /cron addexec <min> <hour> <day> <month> <weekday> <shell command>\nExample: /cron addexec 0 6 * * * df -h",
		LangChinese:            "用法：/cron addexec <分> <时> <日> <月> <周> <shell 命令>\n示例：/cron addexec 0 6 * * * df -h",
		LangTraditionalChinese: "用法：/cron addexec <分> <時> <日> <月> <週> <shell 命令>\n範例：/cron addexec 0 6 * * * df -h",
		LangJapanese:           "使い方: /cron addexec <分> <時> <日> <月> <曜日> <シェルコマンド>\n例: /cron addexec 0 6 * * * df -h",
		LangSpanish:            "Uso: /cron addexec <min> <hora> <día> <mes> <día_semana> <comando shell>\nEjemplo: /cron addexec 0 6 * * * df -h",
	},
	MsgCronEmpty: {
		LangRussian:            "Нет повторяющихся задач.\n(Для разовых напоминаний и отложенных задач используйте /timer)",
		LangEnglish:            "No recurring tasks.\n(For one-shot reminders/delays, use /timer)",
		LangChinese:            "暂无周期任务。\n（一次性提醒/延迟任务请用 /timer 查看）",
		LangTraditionalChinese: "暫無週期任務。\n（一次性提醒/延遲任務請用 /timer 查看）",
		LangJapanese:           "繰り返しタスクはありません。\n（ワンショットのリマインダーは /timer をご利用ください）",
		LangSpanish:            "No hay tareas recurrentes.\n(Para recordatorios únicos use /timer)",
	},
	MsgCronListTitle: {
		LangRussian:            "⏰ Задачи по расписанию (%d)",
		LangEnglish:            "⏰ Scheduled Tasks (%d)",
		LangChinese:            "⏰ 定时任务 (%d)",
		LangTraditionalChinese: "⏰ 定時任務 (%d)",
		LangJapanese:           "⏰ スケジュールタスク (%d)",
		LangSpanish:            "⏰ Tareas programadas (%d)",
	},
	MsgCronListFooter: {
		LangRussian:            "`/cron exec <id>` — запустить сейчас · `/cron del <id>` — удалить · `/cron enable/disable <id>` — включить/выключить · `/cron mute/unmute <id>` — уведомления",
		LangEnglish:            "`/cron exec <id>` trigger now · `/cron del <id>` remove · `/cron enable/disable <id>` toggle · `/cron mute/unmute <id>` mute",
		LangChinese:            "`/cron exec <id>` 立即触发 · `/cron del <id>` 删除 · `/cron enable/disable <id>` 启停 · `/cron mute/unmute <id>` 静音",
		LangTraditionalChinese: "`/cron exec <id>` 立即觸發 · `/cron del <id>` 刪除 · `/cron enable/disable <id>` 啟停 · `/cron mute/unmute <id>` 靜音",
		LangJapanese:           "`/cron exec <id>` 今すぐ実行 · `/cron del <id>` 削除 · `/cron enable/disable <id>` 切替 · `/cron mute/unmute <id>` ミュート",
		LangSpanish:            "`/cron exec <id>` ejecutar ahora · `/cron del <id>` eliminar · `/cron enable/disable <id>` activar/desactivar · `/cron mute/unmute <id>` silenciar",
	},
	MsgCronExecUsage: {
		LangRussian:            "Использование: /cron exec <id>",
		LangEnglish:            "Usage: /cron exec <id>",
		LangChinese:            "用法：/cron exec <id>",
		LangTraditionalChinese: "用法：/cron exec <id>",
		LangJapanese:           "使い方: /cron exec <id>",
		LangSpanish:            "Uso: /cron exec <id>",
	},
	MsgCronTriggered: {
		LangRussian:            "▶️ Задача cron `%s` запущена.",
		LangEnglish:            "▶️ Cron job `%s` triggered.",
		LangChinese:            "▶️ 定时任务 `%s` 已触发。",
		LangTraditionalChinese: "▶️ 定時任務 `%s` 已觸發。",
		LangJapanese:           "▶️ スケジュールタスク `%s` を実行しました。",
		LangSpanish:            "▶️ Tarea programada `%s` ejecutada.",
	},
	MsgCronProjectUnavailable: {
		LangRussian:            "❌ Невозможно запустить эту задачу cron: её проект больше недоступен.",
		LangEnglish:            "❌ This cron job cannot be triggered because its project is no longer available.",
		LangChinese:            "❌ 该定时任务关联的项目已不可用，无法触发。",
		LangTraditionalChinese: "❌ 該定時任務關聯的專案已不可用，無法觸發。",
		LangJapanese:           "❌ このスケジュールタスクは、関連するプロジェクトが利用できないため実行できません。",
		LangSpanish:            "❌ Esta tarea programada no puede ejecutarse porque su proyecto ya no está disponible.",
	},
	MsgCronDelUsage: {
		LangRussian:            "Использование: /cron del <id>",
		LangEnglish:            "Usage: /cron del <id>",
		LangChinese:            "用法：/cron del <id>",
		LangTraditionalChinese: "用法：/cron del <id>",
		LangJapanese:           "使い方: /cron del <id>",
		LangSpanish:            "Uso: /cron del <id>",
	},
	MsgCronDeleted: {
		LangRussian:            "✅ Задача cron `%s` удалена.",
		LangEnglish:            "✅ Cron job `%s` deleted.",
		LangChinese:            "✅ 定时任务 `%s` 已删除。",
		LangTraditionalChinese: "✅ 定時任務 `%s` 已刪除。",
		LangJapanese:           "✅ スケジュールタスク `%s` を削除しました。",
		LangSpanish:            "✅ Tarea programada `%s` eliminada.",
	},
	MsgCronNotFound: {
		LangRussian:            "❌ Задача cron `%s` не найдена.",
		LangEnglish:            "❌ Cron job `%s` not found.",
		LangChinese:            "❌ 定时任务 `%s` 未找到。",
		LangTraditionalChinese: "❌ 定時任務 `%s` 未找到。",
		LangJapanese:           "❌ スケジュールタスク `%s` が見つかりません。",
		LangSpanish:            "❌ Tarea programada `%s` no encontrada.",
	},
	MsgCronEnabled: {
		LangRussian:            "✅ Задача cron `%s` включена.",
		LangEnglish:            "✅ Cron job `%s` enabled.",
		LangChinese:            "✅ 定时任务 `%s` 已启用。",
		LangTraditionalChinese: "✅ 定時任務 `%s` 已啟用。",
		LangJapanese:           "✅ スケジュールタスク `%s` を有効にしました。",
		LangSpanish:            "✅ Tarea programada `%s` habilitada.",
	},
	MsgCronDisabled: {
		LangRussian:            "⏸ Задача cron `%s` выключена.",
		LangEnglish:            "⏸ Cron job `%s` disabled.",
		LangChinese:            "⏸ 定时任务 `%s` 已暂停。",
		LangTraditionalChinese: "⏸ 定時任務 `%s` 已暫停。",
		LangJapanese:           "⏸ スケジュールタスク `%s` を無効にしました。",
		LangSpanish:            "⏸ Tarea programada `%s` deshabilitada.",
	},
	MsgCronMuted: {
		LangRussian:            "🔇 Уведомления задачи cron `%s` отключены (все сообщения скрыты).",
		LangEnglish:            "🔇 Cron job `%s` muted (all messages suppressed).",
		LangChinese:            "🔇 定时任务 `%s` 已静音（所有消息均不发送）。",
		LangTraditionalChinese: "🔇 定時任務 `%s` 已靜音（所有訊息均不發送）。",
		LangJapanese:           "🔇 スケジュールタスク `%s` をミュートしました（全メッセージ抑制）。",
		LangSpanish:            "🔇 Tarea programada `%s` silenciada (todos los mensajes suprimidos).",
	},
	MsgCronUnmuted: {
		LangRussian:            "🔔 Уведомления задачи cron `%s` включены.",
		LangEnglish:            "🔔 Cron job `%s` unmuted.",
		LangChinese:            "🔔 定时任务 `%s` 已取消静音。",
		LangTraditionalChinese: "🔔 定時任務 `%s` 已取消靜音。",
		LangJapanese:           "🔔 スケジュールタスク `%s` のミュートを解除しました。",
		LangSpanish:            "🔔 Tarea programada `%s` reactivada.",
	},
	MsgCronCardHint: {
		LangRussian:            "💡 `/cron add` · `/cron exec <id>` · `/cron del <id>` · `/cron enable/disable <id>` · `/cron mute/unmute <id>`",
		LangEnglish:            "💡 `/cron add` · `/cron exec <id>` · `/cron del <id>` · `/cron enable/disable <id>` · `/cron mute/unmute <id>`",
		LangChinese:            "💡 `/cron add` 添加 · `/cron exec <id>` 触发 · `/cron del <id>` 删除 · `/cron enable/disable <id>` 启停 · `/cron mute/unmute <id>` 静音",
		LangTraditionalChinese: "💡 `/cron add` 新增 · `/cron exec <id>` 觸發 · `/cron del <id>` 刪除 · `/cron enable/disable <id>` 啟停 · `/cron mute/unmute <id>` 靜音",
		LangJapanese:           "💡 `/cron add` 追加 · `/cron exec <id>` 実行 · `/cron del <id>` 削除 · `/cron enable/disable <id>` 切替 · `/cron mute/unmute <id>` ミュート",
		LangSpanish:            "💡 `/cron add` · `/cron exec <id>` · `/cron del <id>` · `/cron enable/disable <id>` · `/cron mute/unmute <id>`",
	},
	MsgCronBtnEnable: {
		LangRussian:            "Включить",
		LangEnglish:            "Enable",
		LangChinese:            "启用",
		LangTraditionalChinese: "啟用",
		LangJapanese:           "有効",
		LangSpanish:            "Activar",
	},
	MsgCronBtnDisable: {
		LangRussian:            "Выключить",
		LangEnglish:            "Disable",
		LangChinese:            "暂停",
		LangTraditionalChinese: "暫停",
		LangJapanese:           "無効",
		LangSpanish:            "Desactivar",
	},
	MsgCronBtnMute: {
		LangRussian:            "Без уведомлений",
		LangEnglish:            "Mute",
		LangChinese:            "静音",
		LangTraditionalChinese: "靜音",
		LangJapanese:           "ミュート",
		LangSpanish:            "Silenciar",
	},
	MsgCronBtnUnmute: {
		LangRussian:            "Уведомлять",
		LangEnglish:            "Unmute",
		LangChinese:            "取消静音",
		LangTraditionalChinese: "取消靜音",
		LangJapanese:           "ミュート解除",
		LangSpanish:            "Reactivar",
	},
	MsgCronBtnDelete: {
		LangRussian:            "Удалить",
		LangEnglish:            "Delete",
		LangChinese:            "删除",
		LangTraditionalChinese: "刪除",
		LangJapanese:           "削除",
		LangSpanish:            "Eliminar",
	},
	MsgCronNextShort: {
		LangRussian:            "Следующий запуск",
		LangEnglish:            "Next",
		LangChinese:            "下次",
		LangTraditionalChinese: "下次",
		LangJapanese:           "次回",
		LangSpanish:            "Prox",
	},
	MsgCronLastShort: {
		LangRussian:            "Последний запуск",
		LangEnglish:            "Last",
		LangChinese:            "上次",
		LangTraditionalChinese: "上次",
		LangJapanese:           "前回",
		LangSpanish:            "Últ",
	},

	// ── Timer (one-shot) ──────────────────────────────────────

	MsgCardTitleTimer: {
		LangRussian:            "Разовый таймер",
		LangEnglish:            "One-Shot Timer",
		LangChinese:            "一次性定时器",
		LangTraditionalChinese: "一次性定時器",
		LangJapanese:           "ワンショットタイマー",
		LangSpanish:            "Temporizador único",
	},
	MsgTimerNotAvailable: {
		LangRussian:            "Планировщик таймеров недоступен.",
		LangEnglish:            "Timer scheduler is not available.",
		LangChinese:            "定时器调度器未启用。",
		LangTraditionalChinese: "定時器調度器未啟用。",
		LangJapanese:           "タイマースケジューラは利用できません。",
		LangSpanish:            "El programador de temporizador no está disponible.",
	},
	MsgTimerUsage: {
		LangRussian:            "Использование:\n/timer add <delay|time> <prompt>\n/timer addexec <delay|time> <command>\n/timer list\n/timer del <id>\n/timer mute <id> · /timer unmute <id>\n\nЗадержка: 30m, 2h, 1h30m. Или точное время: 2026-05-16T09:00\nЕсли часовой пояс не указан, используется местное время системы.",
		LangEnglish:            "Usage:\n/timer add <delay|time> <prompt>\n/timer addexec <delay|time> <command>\n/timer list\n/timer del <id>\n/timer mute <id> · /timer unmute <id>\n\nDelay: 30m, 2h, 1h30m. Or absolute time: 2026-05-16T09:00\nTime without timezone uses system local time.",
		LangChinese:            "用法：\n/timer add <延迟|时间> <任务描述>\n/timer addexec <延迟|时间> <命令>\n/timer list\n/timer del <id>\n/timer mute <id> · /timer unmute <id>\n\n延迟：30m、2h、1h30m。或绝对时间：2026-05-16T09:00\n不带时区的时间按系统本地时区解析。",
		LangTraditionalChinese: "用法：\n/timer add <延遲|時間> <任務描述>\n/timer addexec <延遲|時間> <命令>\n/timer list\n/timer del <id>\n/timer mute <id> · /timer unmute <id>\n\n延遲：30m、2h、1h30m。或絕對時間：2026-05-16T09:00\n不帶時區的時間按系統本地時區解析。",
		LangJapanese:           "使い方:\n/timer add <遅延|時刻> <タスク内容>\n/timer addexec <遅延|時刻> <コマンド>\n/timer list\n/timer del <id>\n/timer mute <id> · /timer unmute <id>\n\n遅延: 30m, 2h, 1h30m。または絶対時刻: 2026-05-16T09:00\nタイムゾーンなしの時刻はシステムのローカルタイムゾーンで解釈されます。",
		LangSpanish:            "Uso:\n/timer add <retraso|hora> <tarea>\n/timer addexec <retraso|hora> <comando>\n/timer list\n/timer del <id>\n/timer mute <id> · /timer unmute <id>\n\nRetraso: 30m, 2h, 1h30m. O hora absoluta: 2026-05-16T09:00\nHora sin zona horaria usa la hora local del sistema.",
	},
	MsgTimerAddUsage: {
		LangRussian:            "Использование: /timer add <delay|time> <prompt>\nПримеры:\n  /timer add 2h Проверь статус PR\n  /timer add 2026-05-16T09:00 Напомни об утренней встрече\nЗадержка: 30m, 2h, 1h30m. Время: формат ISO (2026-05-16T09:00)\nЕсли часовой пояс не указан, используется местное время системы.",
		LangEnglish:            "Usage: /timer add <delay|time> <prompt>\nExamples:\n  /timer add 2h Check PR status\n  /timer add 2026-05-16T09:00 Morning standup reminder\nDelay: 30m, 2h, 1h30m. Time: ISO format (2026-05-16T09:00)\nTime without timezone uses system local time.",
		LangChinese:            "用法：/timer add <延迟|时间> <任务描述>\n示例：\n  /timer add 2h 检查PR状态\n  /timer add 2026-05-16T09:00 早会提醒\n延迟：30m、2h、1h30m。时间：ISO格式（2026-05-16T09:00）\n不带时区的时间按系统本地时区解析。",
		LangTraditionalChinese: "用法：/timer add <延遲|時間> <任務描述>\n範例：\n  /timer add 2h 檢查PR狀態\n  /timer add 2026-05-16T09:00 早會提醒\n延遲：30m、2h、1h30m。時間：ISO格式（2026-05-16T09:00）\n不帶時區的時間按系統本地時區解析。",
		LangJapanese:           "使い方: /timer add <遅延|時刻> <タスク内容>\n例:\n  /timer add 2h PRの状態を確認\n  /timer add 2026-05-16T09:00 朝会リマインダー\n遅延: 30m, 2h, 1h30m。時刻: ISO形式（2026-05-16T09:00）\nタイムゾーンなしの時刻はシステムのローカルタイムゾーンで解釈されます。",
		LangSpanish:            "Uso: /timer add <retraso|hora> <tarea>\nEjemplos:\n  /timer add 2h Verificar estado del PR\n  /timer add 2026-05-16T09:00 Recordatorio de reunión\nRetraso: 30m, 2h, 1h30m. Hora: formato ISO (2026-05-16T09:00)\nHora sin zona horaria usa la hora local del sistema.",
	},
	MsgTimerAdded: {
		LangRussian:            "⏰ Разовое напоминание установлено\nID: `%s`\nСработает через: %s\nЗапрос: %s\n(/timer — просмотр, /cron — повторяющиеся задачи)",
		LangEnglish:            "⏰ Reminder set (one-shot)\nID: `%s`\nFires in: %s\nPrompt: %s\n(use /timer to view, /cron for recurring tasks)",
		LangChinese:            "⏰ 提醒已设定（一次性）\nID: `%s`\n将在 %s 后触发\n内容: %s\n（用 /timer 查看，周期任务请用 /cron）",
		LangTraditionalChinese: "⏰ 提醒已設定（一次性）\nID: `%s`\n將在 %s 後觸發\n內容: %s\n（用 /timer 查看，週期任務請用 /cron）",
		LangJapanese:           "⏰ リマインダーを設定しました（ワンショット）\nID: `%s`\n%s 後に実行\n内容: %s\n（/timer で確認、繰り返しは /cron）",
		LangSpanish:            "⏰ Recordatorio creado (único)\nID: `%s`\nSe ejecuta en: %s\nContenido: %s\n(use /timer para verlos, /cron para tareas recurrentes)",
	},
	MsgTimerAddedExec: {
		LangRussian:            "⏰ Разовый запуск команды оболочки запланирован\nID: `%s`\nСработает через: %s\nКоманда: `%s`\n(/timer — просмотр, /cron — повторяющиеся задачи)",
		LangEnglish:            "⏰ Shell reminder set (one-shot)\nID: `%s`\nFires in: %s\nCommand: `%s`\n(use /timer to view, /cron for recurring tasks)",
		LangChinese:            "⏰ Shell 提醒已设定（一次性）\nID: `%s`\n将在 %s 后触发\n命令: `%s`\n（用 /timer 查看，周期任务请用 /cron）",
		LangTraditionalChinese: "⏰ Shell 提醒已設定（一次性）\nID: `%s`\n將在 %s 後觸發\n命令: `%s`\n（用 /timer 查看，週期任務請用 /cron）",
		LangJapanese:           "⏰ Shell リマインダーを設定しました（ワンショット）\nID: `%s`\n%s 後に実行\nコマンド: `%s`\n（/timer で確認、繰り返しは /cron）",
		LangSpanish:            "⏰ Recordatorio shell creado (único)\nID: `%s`\nSe ejecuta en: %s\nComando: `%s`\n(use /timer para verlos, /cron para tareas recurrentes)",
	},
	MsgTimerAddExecUsage: {
		LangRussian:            "Использование: /timer addexec <delay> <shell command>\nПример: /timer addexec 30m df -h",
		LangEnglish:            "Usage: /timer addexec <delay> <shell command>\nExample: /timer addexec 30m df -h",
		LangChinese:            "用法：/timer addexec <延迟> <shell 命令>\n示例：/timer addexec 30m df -h",
		LangTraditionalChinese: "用法：/timer addexec <延遲> <shell 命令>\n範例：/timer addexec 30m df -h",
		LangJapanese:           "使い方: /timer addexec <遅延> <シェルコマンド>\n例: /timer addexec 30m df -h",
		LangSpanish:            "Uso: /timer addexec <retraso> <comando shell>\nEjemplo: /timer addexec 30m df -h",
	},
	MsgTimerEmpty: {
		LangRussian:            "Нет ожидающих напоминаний.\n(Для повторяющихся задач используйте /cron)",
		LangEnglish:            "No pending reminders.\n(For recurring tasks, use /cron)",
		LangChinese:            "暂无待执行的提醒。\n（周期任务请用 /cron 查看）",
		LangTraditionalChinese: "暫無待執行的提醒。\n（週期任務請用 /cron 查看）",
		LangJapanese:           "保留中のリマインダーはありません。\n（繰り返しタスクは /cron をご利用ください）",
		LangSpanish:            "No hay recordatorios pendientes.\n(Para tareas recurrentes use /cron)",
	},
	MsgTimerListTitle: {
		LangRussian:            "⏰ Ожидающие таймеры (%d)",
		LangEnglish:            "⏰ Pending Timers (%d)",
		LangChinese:            "⏰ 待执行定时器 (%d)",
		LangTraditionalChinese: "⏰ 待執行定時器 (%d)",
		LangJapanese:           "⏰ 保留中のタイマー (%d)",
		LangSpanish:            "⏰ Temporizadores pendientes (%d)",
	},
	MsgTimerListFooter: {
		LangRussian:            "`/timer del <id>` — удалить · `/timer mute/unmute <id>` — уведомления",
		LangEnglish:            "`/timer del <id>` remove · `/timer mute/unmute <id>` mute",
		LangChinese:            "`/timer del <id>` 删除 · `/timer mute/unmute <id>` 静音",
		LangTraditionalChinese: "`/timer del <id>` 刪除 · `/timer mute/unmute <id>` 靜音",
		LangJapanese:           "`/timer del <id>` 削除 · `/timer mute/unmute <id>` ミュート",
		LangSpanish:            "`/timer del <id>` eliminar · `/timer mute/unmute <id>` silenciar",
	},
	MsgTimerDelUsage: {
		LangRussian:            "Использование: /timer del <id>",
		LangEnglish:            "Usage: /timer del <id>",
		LangChinese:            "用法：/timer del <id>",
		LangTraditionalChinese: "用法：/timer del <id>",
		LangJapanese:           "使い方: /timer del <id>",
		LangSpanish:            "Uso: /timer del <id>",
	},
	MsgTimerMuteUsage: {
		LangRussian:            "Использование: /timer mute <id> · /timer unmute <id>",
		LangEnglish:            "Usage: /timer mute <id> · /timer unmute <id>",
		LangChinese:            "用法：/timer mute <id> · /timer unmute <id>",
		LangTraditionalChinese: "用法：/timer mute <id> · /timer unmute <id>",
		LangJapanese:           "使い方: /timer mute <id> · /timer unmute <id>",
		LangSpanish:            "Uso: /timer mute <id> · /timer unmute <id>",
	},
	MsgTimerDeleted: {
		LangRussian:            "✅ Таймер `%s` отменён.",
		LangEnglish:            "✅ Timer `%s` cancelled.",
		LangChinese:            "✅ 定时器 `%s` 已取消。",
		LangTraditionalChinese: "✅ 定時器 `%s` 已取消。",
		LangJapanese:           "✅ タイマー `%s` をキャンセルしました。",
		LangSpanish:            "✅ Temporizador `%s` cancelado.",
	},
	MsgTimerNotFound: {
		LangRussian:            "❌ Таймер `%s` не найден.",
		LangEnglish:            "❌ Timer `%s` not found.",
		LangChinese:            "❌ 定时器 `%s` 未找到。",
		LangTraditionalChinese: "❌ 定時器 `%s` 未找到。",
		LangJapanese:           "❌ タイマー `%s` が見つかりません。",
		LangSpanish:            "❌ Temporizador `%s` no encontrado.",
	},
	MsgTimerMuted: {
		LangRussian:            "🔇 Уведомления таймера `%s` отключены.",
		LangEnglish:            "🔇 Timer `%s` muted.",
		LangChinese:            "🔇 定时器 `%s` 已静音。",
		LangTraditionalChinese: "🔇 定時器 `%s` 已靜音。",
		LangJapanese:           "🔇 タイマー `%s` をミュートしました。",
		LangSpanish:            "🔇 Temporizador `%s` silenciado.",
	},
	MsgTimerUnmuted: {
		LangRussian:            "🔔 Уведомления таймера `%s` включены.",
		LangEnglish:            "🔔 Timer `%s` unmuted.",
		LangChinese:            "🔔 定时器 `%s` 已取消静音。",
		LangTraditionalChinese: "🔔 定時器 `%s` 已取消靜音。",
		LangJapanese:           "🔔 タイマー `%s` のミュートを解除しました。",
		LangSpanish:            "🔔 Temporizador `%s` reactivado.",
	},
	MsgTimerCardHint: {
		LangRussian:            "💡 `/timer add <delay> <prompt>` · `/timer del <id>` · `/timer mute/unmute <id>`",
		LangEnglish:            "💡 `/timer add <delay> <prompt>` · `/timer del <id>` · `/timer mute/unmute <id>`",
		LangChinese:            "💡 `/timer add <延迟> <内容>` 添加 · `/timer del <id>` 删除 · `/timer mute/unmute <id>` 静音",
		LangTraditionalChinese: "💡 `/timer add <延遲> <內容>` 新增 · `/timer del <id>` 刪除 · `/timer mute/unmute <id>` 靜音",
		LangJapanese:           "💡 `/timer add <遅延> <内容>` 追加 · `/timer del <id>` 削除 · `/timer mute/unmute <id>` ミュート",
		LangSpanish:            "💡 `/timer add <retraso> <tarea>` · `/timer del <id>` · `/timer mute/unmute <id>`",
	},
	MsgTimerBtnMute: {
		LangRussian:            "Без уведомлений",
		LangEnglish:            "Mute",
		LangChinese:            "静音",
		LangTraditionalChinese: "靜音",
		LangJapanese:           "ミュート",
		LangSpanish:            "Silenciar",
	},
	MsgTimerBtnUnmute: {
		LangRussian:            "Уведомлять",
		LangEnglish:            "Unmute",
		LangChinese:            "取消静音",
		LangTraditionalChinese: "取消靜音",
		LangJapanese:           "ミュート解除",
		LangSpanish:            "Reactivar",
	},
	MsgTimerBtnDelete: {
		LangRussian:            "Отменить таймер",
		LangEnglish:            "Cancel Timer",
		LangChinese:            "取消定时器",
		LangTraditionalChinese: "取消定時器",
		LangJapanese:           "タイマーをキャンセル",
		LangSpanish:            "Cancelar temporizador",
	},
	MsgTimerIDLabel: {
		LangRussian: "ID: %s\n",
		LangEnglish: "ID: %s\n", LangChinese: "ID：%s\n", LangTraditionalChinese: "ID：%s\n",
		LangJapanese: "ID: %s\n", LangSpanish: "ID: %s\n",
	},
	MsgTimerScheduledLabel: {
		LangRussian:            "Запланировано: %s (осталось: %s)\n",
		LangEnglish:            "Scheduled: %s (%s remaining)\n",
		LangChinese:            "计划: %s（剩余 %s）\n",
		LangTraditionalChinese: "計劃: %s（剩餘 %s）\n",
		LangJapanese:           "予定: %s（残り %s）\n",
		LangSpanish:            "Programado: %s (%s restante)\n",
	},
	MsgTimerFailedSuffix: {
		LangRussian: " (ошибка: %s)",
		LangEnglish: " (failed: %s)", LangChinese: "（失败：%s）", LangTraditionalChinese: "（失敗：%s）",
		LangJapanese: "（失敗: %s）", LangSpanish: " (falló: %s)",
	},

	MsgStatusTitle: {
		LangRussian: "Состояние cc-connect\n\nПроект: %s\nАгент: %s\nРабочий каталог: %s\nПлатформы: %s\nВремя работы: %s\nЯзык: %s\n%s%s%s%s%s%s",
		LangEnglish: "cc-connect Status\n\n" +
			"Project: %s\n" +
			"Agent: %s\n" +
			"Work Dir: %s\n" +
			"Platforms: %s\n" +
			"Uptime: %s\n" +
			"Language: %s\n" +
			"%s" + "%s" + "%s" + "%s" + "%s" + "%s",
		LangChinese: "cc-connect 状态\n\n" +
			"项目: %s\n" +
			"Agent: %s\n" +
			"工作目录: %s\n" +
			"平台: %s\n" +
			"运行时间: %s\n" +
			"语言: %s\n" +
			"%s" + "%s" + "%s" + "%s" + "%s" + "%s",
		LangTraditionalChinese: "cc-connect 狀態\n\n" +
			"項目: %s\n" +
			"Agent: %s\n" +
			"工作目錄: %s\n" +
			"平台: %s\n" +
			"運行時間: %s\n" +
			"語言: %s\n" +
			"%s" + "%s" + "%s" + "%s" + "%s" + "%s",
		LangJapanese: "cc-connect ステータス\n\n" +
			"プロジェクト: %s\n" +
			"エージェント: %s\n" +
			"作業ディレクトリ: %s\n" +
			"プラットフォーム: %s\n" +
			"稼働時間: %s\n" +
			"言語: %s\n" +
			"%s" + "%s" + "%s" + "%s" + "%s" + "%s",
		LangSpanish: "Estado de cc-connect\n\n" +
			"Proyecto: %s\n" +
			"Agente: %s\n" +
			"Directorio: %s\n" +
			"Plataformas: %s\n" +
			"Tiempo activo: %s\n" +
			"Idioma: %s\n" +
			"%s" + "%s" + "%s" + "%s" + "%s" + "%s",
	},
	MsgReplyFooterRemaining: {
		LangRussian:            "осталось %d%%",
		LangEnglish:            "%d%% left",
		LangChinese:            "剩余 %d%%",
		LangTraditionalChinese: "剩餘 %d%%",
		LangJapanese:           "残り %d%%",
		LangSpanish:            "%d%% restante",
	},
	MsgModelCurrent: {
		LangRussian:            "Текущая модель: %s",
		LangEnglish:            "Current model: %s",
		LangChinese:            "当前模型: %s",
		LangTraditionalChinese: "當前模型: %s",
		LangJapanese:           "現在のモデル: %s",
		LangSpanish:            "Modelo actual: %s",
	},
	MsgModelChanged: {
		LangRussian:            "Выбрана модель `%s`. Она будет использоваться в текущей и всех последующих сессиях.",
		LangEnglish:            "Model switched to `%s`. This session and all future sessions will use it.",
		LangChinese:            "模型已切换为 `%s`，当前会话与后续会话均使用此模型。",
		LangTraditionalChinese: "模型已切換為 `%s`，當前會話與後續會話均使用此模型。",
		LangJapanese:           "モデルを `%s` に切り替えました。このセッションと今後のセッションで使用されます。",
		LangSpanish:            "Modelo cambiado a `%s`. Esta sesión y las futuras usarán este modelo.",
	},
	MsgModelChangeQueued: {
		LangRussian:            "Выбрана модель `%s`. Она начнёт работать после завершения текущего ответа.",
		LangEnglish:            "Model switched to `%s`. A reply is still in progress; the new model takes effect once it finishes.",
		LangChinese:            "模型已切换为 `%s`。当前回复仍在进行中，新模型将在其完成后生效。",
		LangTraditionalChinese: "模型已切換為 `%s`。目前回覆仍在進行中，新模型將在其完成後生效。",
		LangJapanese:           "モデルを `%s` に切り替えました。現在の応答が進行中のため、完了後に新しいモデルが適用されます。",
		LangSpanish:            "Modelo cambiado a `%s`. Hay una respuesta en curso; el nuevo modelo se aplicará cuando termine.",
	},
	MsgModelSessionChanged: {
		LangEnglish:            "Model for this session switched to `%s`. Other sessions and the default model for new sessions are unchanged.",
		LangChinese:            "当前会话的模型已切换为 `%s`，其他会话和新会话的默认模型不变。",
		LangTraditionalChinese: "當前會話的模型已切換為 `%s`，其他會話和新會話的預設模型不變。",
		LangJapanese:           "このセッションのモデルを `%s` に切り替えました。他のセッションと新規セッションのデフォルトモデルは変わりません。",
		LangSpanish:            "El modelo de esta sesión cambió a `%s`. Las demás sesiones y el modelo predeterminado de las sesiones nuevas no cambian.",
	},
	MsgModelSessionPinNotOnProvider: {
		LangEnglish:            "Note: this session is pinned to model `%s`, which provider `%s` does not list. Use /model switch to pick one of its models, or the next turn may fail.",
		LangChinese:            "注意：当前会话固定的模型 `%s` 不在 provider `%s` 的模型列表里，请用 /model switch 换一个它支持的模型，否则下一轮可能会报错。",
		LangTraditionalChinese: "注意：當前會話固定的模型 `%s` 不在 provider `%s` 的模型列表裡，請用 /model switch 換一個它支援的模型，否則下一輪可能會報錯。",
		LangJapanese:           "注意: このセッションに固定されたモデル `%s` はプロバイダー `%s` のモデル一覧にありません。/model switch で対応モデルに切り替えないと、次のターンが失敗する可能性があります。",
		LangSpanish:            "Aviso: esta sesión tiene fijado el modelo `%s`, que el proveedor `%s` no incluye en su lista. Usa /model switch para elegir uno de sus modelos o el siguiente turno puede fallar.",
	},
	MsgModelSessionChangeQueued: {
		LangEnglish:            "Model for this session switched to `%s`. A reply is still in progress; the new model takes effect once it finishes. Other sessions are unchanged.",
		LangChinese:            "当前会话的模型已切换为 `%s`。当前回复仍在进行中，新模型将在其完成后生效；其他会话不受影响。",
		LangTraditionalChinese: "當前會話的模型已切換為 `%s`。目前回覆仍在進行中，新模型將在其完成後生效；其他會話不受影響。",
		LangJapanese:           "このセッションのモデルを `%s` に切り替えました。現在の応答が進行中のため、完了後に新しいモデルが適用されます。他のセッションは変わりません。",
		LangSpanish:            "El modelo de esta sesión cambió a `%s`. Hay una respuesta en curso; el nuevo modelo se aplicará cuando termine. Las demás sesiones no cambian.",
	},
	MsgModelSessionDefault: {
		LangEnglish:            "Default model for new sessions: %s",
		LangChinese:            "新会话默认模型: %s",
		LangTraditionalChinese: "新會話預設模型: %s",
		LangJapanese:           "新規セッションのデフォルトモデル: %s",
		LangSpanish:            "Modelo predeterminado para sesiones nuevas: %s",
	},
	MsgModelSessionScopeUnsupported: {
		LangEnglish:            "This agent does not support per-session model switching (model_scope = \"session\").",
		LangChinese:            "当前 Agent 不支持按会话切换模型（model_scope = \"session\"）。",
		LangTraditionalChinese: "當前 Agent 不支援按會話切換模型（model_scope = \"session\"）。",
		LangJapanese:           "このエージェントはセッション単位のモデル切り替え（model_scope = \"session\"）をサポートしていません。",
		LangSpanish:            "Este agente no soporta el cambio de modelo por sesión (model_scope = \"session\").",
	},
	MsgModelChangeFailed: {
		LangRussian:            "❌ Не удалось сменить модель: %v",
		LangEnglish:            "❌ Failed to change model: %v",
		LangChinese:            "❌ 切换模型失败: %v",
		LangTraditionalChinese: "❌ 切換模型失敗: %v",
		LangJapanese:           "❌ モデルの切り替えに失敗しました: %v",
		LangSpanish:            "❌ Error al cambiar el modelo: %v",
	},
	MsgModelCardSwitching: {
		LangRussian:            "Переключаю модель на `%s`...",
		LangEnglish:            "Switching model to `%s`...",
		LangChinese:            "正在切换模型为 `%s`...",
		LangTraditionalChinese: "正在切換模型為 `%s`...",
		LangJapanese:           "モデルを `%s` に切り替えています...",
		LangSpanish:            "Cambiando el modelo a `%s`...",
	},
	MsgModelCardSwitched: {
		LangRussian:            "Выбрана модель `%s`.",
		LangEnglish:            "Model switched to `%s`.",
		LangChinese:            "模型已切换为 `%s`。",
		LangTraditionalChinese: "模型已切換為 `%s`。",
		LangJapanese:           "モデルを `%s` に切り替えました。",
		LangSpanish:            "Modelo cambiado a `%s`.",
	},
	MsgModelSwitchSession: {
		LangRussian:            "⚠️ Защитные механизмы `%[1]s` отклонили этот запрос%[2]s, поэтому вместо неё отвечает `%[3]s`. Эта модель останется активной до конца сессии. Для возврата отправьте `/model %[1]s`.",
		LangEnglish:            "⚠️ `%[1]s`'s safeguards declined this request%[2]s, so `%[3]s` is answering instead and the rest of this session stays on it. Send `/model %[1]s` to switch back.",
		LangChinese:            "⚠️ `%[1]s` 的安全机制拦下了这条请求%[2]s，改由 `%[3]s` 回答，本会话后面也会一直用它。发送 `/model %[1]s` 可切回。",
		LangTraditionalChinese: "⚠️ `%[1]s` 的安全機制攔下了這條請求%[2]s，改由 `%[3]s` 回答，本會話後面也會一直使用它。傳送 `/model %[1]s` 可切回。",
		LangJapanese:           "⚠️ `%[1]s` のセーフガードがこのリクエストを拒否したため%[2]s、`%[3]s` が代わりに回答しています。このセッションの残りも `%[3]s` のままです。`/model %[1]s` で元に戻せます。",
		LangSpanish:            "⚠️ Las salvaguardas de `%[1]s` rechazaron esta solicitud%[2]s, así que `%[3]s` responde en su lugar y el resto de esta sesión seguirá con él. Envía `/model %[1]s` para volver.",
	},
	MsgModelSwitchResponse: {
		LangRussian:            "⚠️ Защитные механизмы `%[1]s` отклонили часть этого запроса%[2]s; на эту часть ответила `%[3]s`. Модель сессии не изменилась.",
		LangEnglish:            "⚠️ `%[1]s`'s safeguards declined part of this turn%[2]s; `%[3]s` answered that part instead. The session model is unchanged.",
		LangChinese:            "⚠️ `%[1]s` 的安全机制拦下了本轮的一部分请求%[2]s，那部分改由 `%[3]s` 回答；会话模型不变。",
		LangTraditionalChinese: "⚠️ `%[1]s` 的安全機制攔下了本輪的一部分請求%[2]s，那部分改由 `%[3]s` 回答；會話模型不變。",
		LangJapanese:           "⚠️ `%[1]s` のセーフガードがこのターンの一部を拒否したため%[2]s、その部分は `%[3]s` が回答しました。セッションのモデルは変わりません。",
		LangSpanish:            "⚠️ Las salvaguardas de `%[1]s` rechazaron parte de este turno%[2]s; `%[3]s` respondió esa parte. El modelo de la sesión no cambia.",
	},
	MsgModelCardSwitchFailed: {
		LangRussian:            "Не удалось сменить модель: %v",
		LangEnglish:            "Failed to switch model: %v",
		LangChinese:            "切换模型失败: %v",
		LangTraditionalChinese: "切換模型失敗: %v",
		LangJapanese:           "モデルの切り替えに失敗しました: %v",
		LangSpanish:            "Error al cambiar el modelo: %v",
	},
	MsgModelNotSupported: {
		LangRussian:            "Этот агент не поддерживает смену модели.",
		LangEnglish:            "This agent does not support model switching.",
		LangChinese:            "当前 Agent 不支持模型切换。",
		LangTraditionalChinese: "當前 Agent 不支援模型切換。",
		LangJapanese:           "このエージェントはモデルの切り替えをサポートしていません。",
		LangSpanish:            "Este agente no soporta el cambio de modelo.",
	},
	MsgReasoningCurrent: {
		LangRussian:            "Текущий уровень рассуждений: %s",
		LangEnglish:            "Current reasoning effort: %s",
		LangChinese:            "当前推理强度: %s",
		LangTraditionalChinese: "當前推理強度: %s",
		LangJapanese:           "現在の推論強度: %s",
		LangSpanish:            "Esfuerzo de razonamiento actual: %s",
	},
	MsgReasoningChanged: {
		LangRussian:            "Выбран уровень рассуждений `%s`. Настройка будет использоваться в новых сессиях.",
		LangEnglish:            "Reasoning effort switched to `%s`. New sessions will use this setting.",
		LangChinese:            "推理强度已切换为 `%s`，新会话将使用此设置。",
		LangTraditionalChinese: "推理強度已切換為 `%s`，新會話將使用此設定。",
		LangJapanese:           "推論強度を `%s` に切り替えました。新しいセッションで使用されます。",
		LangSpanish:            "Esfuerzo de razonamiento cambiado a `%s`. Las nuevas sesiones usarán esta configuración.",
	},
	MsgReasoningSessionChanged: {
		LangEnglish:            "Reasoning effort for this session switched to `%s`. Other sessions and the default effort for new sessions are unchanged.",
		LangChinese:            "当前会话的推理强度已切换为 `%s`，其他会话和新会话的默认推理强度不变。",
		LangTraditionalChinese: "當前會話的推理強度已切換為 `%s`，其他會話和新會話的預設推理強度不變。",
		LangJapanese:           "このセッションの推論強度を `%s` に切り替えました。他のセッションと新規セッションのデフォルトは変わりません。",
		LangSpanish:            "El esfuerzo de razonamiento de esta sesión cambió a `%s`. Las demás sesiones y el valor predeterminado de las sesiones nuevas no cambian.",
	},
	MsgReasoningSessionChangeQueued: {
		LangEnglish:            "Reasoning effort for this session switched to `%s`. A reply is still in progress; the new effort takes effect once it finishes. Other sessions are unchanged.",
		LangChinese:            "当前会话的推理强度已切换为 `%s`。当前回复仍在进行中，新推理强度将在其完成后生效；其他会话不受影响。",
		LangTraditionalChinese: "當前會話的推理強度已切換為 `%s`。當前回覆仍在進行中，新推理強度將在其完成後生效；其他會話不受影響。",
		LangJapanese:           "このセッションの推論強度を `%s` に切り替えました。応答がまだ進行中のため、完了後に新しい推論強度が適用されます。他のセッションは変わりません。",
		LangSpanish:            "El esfuerzo de razonamiento de esta sesión cambió a `%s`. Aún hay una respuesta en curso; el nuevo valor se aplicará cuando termine. Las demás sesiones no cambian.",
	},
	MsgReasoningNotSupported: {
		LangRussian:            "Этот агент не поддерживает смену уровня рассуждений.",
		LangEnglish:            "This agent does not support reasoning effort switching.",
		LangChinese:            "当前 Agent 不支持推理强度切换。",
		LangTraditionalChinese: "當前 Agent 不支援推理強度切換。",
		LangJapanese:           "このエージェントは推論強度の切り替えをサポートしていません。",
		LangSpanish:            "Este agente no soporta el cambio de esfuerzo de razonamiento.",
	},
	MsgMemoryNotSupported: {
		LangRussian:            "Этот агент не поддерживает файлы памяти.",
		LangEnglish:            "This agent does not support memory files.",
		LangChinese:            "当前 Agent 不支持记忆文件。",
		LangTraditionalChinese: "當前 Agent 不支援記憶檔案。",
		LangJapanese:           "このエージェントはメモリファイルをサポートしていません。",
		LangSpanish:            "Este agente no soporta archivos de memoria.",
	},
	MsgMemoryShowProject: {
		LangRussian:            "📝 **Память проекта** (`%s`)\n\n%s",
		LangEnglish:            "📝 **Project Memory** (`%s`)\n\n%s",
		LangChinese:            "📝 **项目记忆** (`%s`)\n\n%s",
		LangTraditionalChinese: "📝 **項目記憶** (`%s`)\n\n%s",
		LangJapanese:           "📝 **プロジェクトメモリ** (`%s`)\n\n%s",
		LangSpanish:            "📝 **Memoria del proyecto** (`%s`)\n\n%s",
	},
	MsgMemoryShowGlobal: {
		LangRussian:            "📝 **Общая память** (`%s`)\n\n%s",
		LangEnglish:            "📝 **Global Memory** (`%s`)\n\n%s",
		LangChinese:            "📝 **全局记忆** (`%s`)\n\n%s",
		LangTraditionalChinese: "📝 **全域記憶** (`%s`)\n\n%s",
		LangJapanese:           "📝 **グローバルメモリ** (`%s`)\n\n%s",
		LangSpanish:            "📝 **Memoria global** (`%s`)\n\n%s",
	},
	MsgMemoryEmpty: {
		LangRussian:            "📝 `%s`\n\n(пусто — содержимого пока нет)",
		LangEnglish:            "📝 `%s`\n\n(empty — no content yet)",
		LangChinese:            "📝 `%s`\n\n（空 — 尚无内容）",
		LangTraditionalChinese: "📝 `%s`\n\n（空 — 尚無內容）",
		LangJapanese:           "📝 `%s`\n\n（空 — まだ内容がありません）",
		LangSpanish:            "📝 `%s`\n\n(vacío — aún sin contenido)",
	},
	MsgMemoryAdded: {
		LangRussian:            "✅ Добавлено в `%s`",
		LangEnglish:            "✅ Added to `%s`",
		LangChinese:            "✅ 已追加到 `%s`",
		LangTraditionalChinese: "✅ 已追加到 `%s`",
		LangJapanese:           "✅ `%s` に追加しました",
		LangSpanish:            "✅ Agregado a `%s`",
	},
	MsgMemoryAddFailed: {
		LangRussian:            "❌ Не удалось записать файл памяти: %v",
		LangEnglish:            "❌ Failed to write memory file: %v",
		LangChinese:            "❌ 写入记忆文件失败: %v",
		LangTraditionalChinese: "❌ 寫入記憶檔案失敗: %v",
		LangJapanese:           "❌ メモリファイルの書き込みに失敗しました: %v",
		LangSpanish:            "❌ Error al escribir archivo de memoria: %v",
	},
	MsgUsageNotSupported: {
		LangRussian:            "Текущий агент не поддерживает `/usage`.",
		LangEnglish:            "Current agent does not support `/usage`.",
		LangChinese:            "当前 Agent 不支持 `/usage`。",
		LangTraditionalChinese: "目前 Agent 不支援 `/usage`。",
		LangJapanese:           "現在のエージェントは `/usage` をサポートしていません。",
		LangSpanish:            "El agente actual no admite `/usage`.",
	},
	MsgUsageFetchFailed: {
		LangRussian:            "Не удалось получить данные об использовании: %v",
		LangEnglish:            "Failed to fetch usage: %v",
		LangChinese:            "获取 usage 失败：%v",
		LangTraditionalChinese: "取得 usage 失敗：%v",
		LangJapanese:           "usage の取得に失敗しました: %v",
		LangSpanish:            "No se pudo obtener usage: %v",
	},
	MsgMemoryAddUsage: {
		LangRussian: "Использование:\n`/memory` — показать память проекта\n`/memory add <text>` — добавить в память проекта\n`/memory global` — показать общую память\n`/memory global add <text>` — добавить в общую память",
		LangEnglish: "Usage:\n" +
			"`/memory` — show project memory\n" +
			"`/memory add <text>` — add to project memory\n" +
			"`/memory global` — show global memory\n" +
			"`/memory global add <text>` — add to global memory",
		LangChinese: "用法：\n" +
			"`/memory` — 查看项目记忆\n" +
			"`/memory add <文本>` — 追加到项目记忆\n" +
			"`/memory global` — 查看全局记忆\n" +
			"`/memory global add <文本>` — 追加到全局记忆",
		LangTraditionalChinese: "用法：\n" +
			"`/memory` — 查看項目記憶\n" +
			"`/memory add <文字>` — 追加到項目記憶\n" +
			"`/memory global` — 查看全域記憶\n" +
			"`/memory global add <文字>` — 追加到全域記憶",
		LangJapanese: "使い方:\n" +
			"`/memory` — プロジェクトメモリを表示\n" +
			"`/memory add <テキスト>` — プロジェクトメモリに追加\n" +
			"`/memory global` — グローバルメモリを表示\n" +
			"`/memory global add <テキスト>` — グローバルメモリに追加",
		LangSpanish: "Uso:\n" +
			"`/memory` — ver memoria del proyecto\n" +
			"`/memory add <texto>` — agregar a memoria del proyecto\n" +
			"`/memory global` — ver memoria global\n" +
			"`/memory global add <texto>` — agregar a memoria global",
	},
	MsgCompressNotSupported: {
		LangRussian:            "Этот агент не поддерживает сжатие контекста.",
		LangEnglish:            "This agent does not support context compression.",
		LangChinese:            "当前 Agent 不支持上下文压缩。可以使用 `/new` 开始新会话。",
		LangTraditionalChinese: "當前 Agent 不支援上下文壓縮。可以使用 `/new` 開始新會話。",
		LangJapanese:           "このエージェントはコンテキスト圧縮をサポートしていません。`/new` で新しいセッションを開始できます。",
		LangSpanish:            "Este agente no soporta la compresión de contexto. Puede usar `/new` para iniciar una nueva sesión.",
	},
	MsgCompressing: {
		LangRussian:            "🗜 Сжимаю контекст...",
		LangEnglish:            "🗜 Compressing context...",
		LangChinese:            "🗜 正在压缩上下文...",
		LangTraditionalChinese: "🗜 正在壓縮上下文...",
		LangJapanese:           "🗜 コンテキストを圧縮中...",
		LangSpanish:            "🗜 Comprimiendo contexto...",
	},
	MsgCompressNoSession: {
		LangRussian:            "Нет активной сессии для сжатия. Сначала отправьте сообщение.",
		LangEnglish:            "No active session to compress. Send a message first.",
		LangChinese:            "没有活跃的会话可以压缩。请先发送一条消息。",
		LangTraditionalChinese: "沒有活躍的會話可以壓縮。請先發送一條訊息。",
		LangJapanese:           "圧縮するアクティブなセッションがありません。まずメッセージを送信してください。",
		LangSpanish:            "No hay sesión activa para comprimir. Envíe un mensaje primero.",
	},
	MsgCompressDone: {
		LangRussian:            "✅ Контекст сжат.",
		LangEnglish:            "✅ Context compressed.",
		LangChinese:            "✅ 上下文压缩完成。",
		LangTraditionalChinese: "✅ 上下文壓縮完成。",
		LangJapanese:           "✅ コンテキスト圧縮完了。",
		LangSpanish:            "✅ Contexto comprimido.",
	},
	MsgRetryNotSupported: {
		LangEnglish:            "This agent does not support retrying the latest message.",
		LangChinese:            "当前 Agent 不支持撤回并重试上一条消息。",
		LangTraditionalChinese: "當前 Agent 不支援撤回並重試上一條訊息。",
		LangJapanese:           "このエージェントは直前のメッセージの取り消しと再試行をサポートしていません。",
		LangSpanish:            "Este agente no admite retirar y reintentar el último mensaje.",
	},
	MsgRetryHasAttachments: {
		LangEnglish:            "The latest message has attachments, which /retry cannot resend yet. Send it again instead.",
		LangChinese:            "上一条消息带有附件，/retry 暂时无法重发附件，请直接重新发送。",
		LangTraditionalChinese: "上一條訊息帶有附件，/retry 暫時無法重發附件，請直接重新傳送。",
		LangJapanese:           "直前のメッセージには添付ファイルがあり、/retry ではまだ再送できません。もう一度送信してください。",
		LangSpanish:            "El último mensaje tiene adjuntos, que /retry aún no puede reenviar. Envíalo de nuevo.",
	},
	MsgRetryResendFailed: {
		LangEnglish:            "The previous turn was rolled back, but resending failed. Send this message again to continue:\n\n%s",
		LangChinese:            "上一轮已撤回，但重发失败。重新发送下面这条消息即可继续：\n\n%s",
		LangTraditionalChinese: "上一輪已撤回，但重發失敗。重新傳送下面這則訊息即可繼續：\n\n%s",
		LangJapanese:           "直前のターンは取り消されましたが、再送に失敗しました。続けるには次のメッセージをもう一度送信してください：\n\n%s",
		LangSpanish:            "El turno anterior se retiró, pero el reenvío falló. Envía este mensaje de nuevo para continuar:\n\n%s",
	},
	MsgRetryNoSession: {
		LangEnglish:            "No active session to retry.",
		LangChinese:            "没有可重试的活跃会话。",
		LangTraditionalChinese: "沒有可重試的活躍會話。",
		LangJapanese:           "再試行できるアクティブなセッションがありません。",
		LangSpanish:            "No hay una sesión activa para reintentar.",
	},
	MsgRetryNoMessage: {
		LangEnglish:            "No previous user message to retry.",
		LangChinese:            "没有可撤回重试的上一条用户消息。",
		LangTraditionalChinese: "沒有可撤回重試的上一條使用者訊息。",
		LangJapanese:           "再試行できる直前のユーザーメッセージがありません。",
		LangSpanish:            "No hay un mensaje anterior del usuario para reintentar.",
	},
	MsgRetryToolBlocked: {
		LangEnglish:            "The latest turn used tools, so it was not retried to avoid repeating side effects.",
		LangChinese:            "上一轮已经执行过工具，为避免重复操作，不能撤回重试。",
		LangTraditionalChinese: "上一輪已經執行過工具，為避免重複操作，不能撤回重試。",
		LangJapanese:           "直前のターンではツールが実行されたため、副作用の重複を避けるため再試行できません。",
		LangSpanish:            "El último turno usó herramientas; no se reintentó para evitar repetir efectos secundarios.",
	},
	MsgRetryTurnMismatch: {
		LangEnglish:            "The agent's latest message does not match the last message here (it may not have reached the agent), so nothing was reverted. Send it again as a normal message.",
		LangChinese:            "Agent 那边的最新消息和这里的上一条对不上（可能没送到 Agent），没有撤回任何内容。请直接重新发送这条消息。",
		LangTraditionalChinese: "Agent 那邊的最新訊息和這裡的上一條對不上（可能沒送到 Agent），沒有撤回任何內容。請直接重新傳送這則訊息。",
		LangJapanese:           "エージェント側の最新メッセージがここの直前のメッセージと一致しません（エージェントに届いていない可能性があります）。何も取り消していません。通常のメッセージとして再送してください。",
		LangSpanish:            "El último mensaje del agente no coincide con el último mensaje de aquí (puede que no le haya llegado), así que no se revirtió nada. Envíalo de nuevo como un mensaje normal.",
	},
	MsgRetryTurnTooLong: {
		LangEnglish:            "The latest turn is too long for /retry to find its message (100 or more messages since you sent it), so nothing was reverted. Send the message again as a normal message.",
		LangChinese:            "最新这一轮太长了（发出后已经有 100 条及以上消息），/retry 找不到你那条消息，没有撤回任何内容。请直接重新发送这条消息。",
		LangTraditionalChinese: "最新這一輪太長了（送出後已經有 100 則及以上訊息），/retry 找不到你那則訊息，沒有撤回任何內容。請直接重新傳送這則訊息。",
		LangJapanese:           "最新のターンが長すぎて（送信後のメッセージが 100 件以上あります）、/retry が元のメッセージを見つけられません。何も取り消していません。通常のメッセージとして再送してください。",
		LangSpanish:            "El último turno es demasiado largo para que /retry encuentre tu mensaje (100 mensajes o más desde que lo enviaste), así que no se revirtió nada. Envíalo de nuevo como un mensaje normal.",
	},
	MsgRetryFailed: {
		LangEnglish:            "Failed to retry the latest message: %v",
		LangChinese:            "撤回重试上一条消息失败：%v",
		LangTraditionalChinese: "撤回重試上一條訊息失敗：%v",
		LangJapanese:           "直前のメッセージを再試行できませんでした: %v",
		LangSpanish:            "No se pudo reintentar el último mensaje: %v",
	},

	// Inline strings for engine.go commands
	MsgStatusMode: {
		LangRussian:            "Режим: %s\n",
		LangEnglish:            "Mode: %s\n",
		LangChinese:            "权限模式: %s\n",
		LangTraditionalChinese: "權限模式: %s\n",
		LangJapanese:           "権限モード: %s\n",
		LangSpanish:            "Modo: %s\n",
	},
	MsgStatusSession: {
		LangRussian:            "Сессия: %s (сообщений: %d)\n",
		LangEnglish:            "Session: %s (messages: %d)\n",
		LangChinese:            "当前会话: %s (消息: %d)\n",
		LangTraditionalChinese: "當前會話: %s (訊息: %d)\n",
		LangJapanese:           "セッション: %s (メッセージ: %d)\n",
		LangSpanish:            "Sesión: %s (mensajes: %d)\n",
	},
	MsgStatusCron: {
		LangRussian:            "Задач cron: %d (включено: %d)\n",
		LangEnglish:            "Cron jobs: %d (enabled: %d)\n",
		LangChinese:            "定时任务: %d (启用: %d)\n",
		LangTraditionalChinese: "定時任務: %d (啟用: %d)\n",
		LangJapanese:           "スケジュールタスク: %d (有効: %d)\n",
		LangSpanish:            "Tareas programadas: %d (habilitadas: %d)\n",
	},
	MsgStatusThinkingMessages: {
		LangRussian:            "Сообщения о рассуждениях: %s\n",
		LangEnglish:            "Thinking messages: %s\n",
		LangChinese:            "思考消息: %s\n",
		LangTraditionalChinese: "思考訊息: %s\n",
		LangJapanese:           "思考メッセージ: %s\n",
		LangSpanish:            "Mensajes de razonamiento: %s\n",
	},
	MsgStatusToolMessages: {
		LangRussian:            "Ход работы инструментов: %s\n",
		LangEnglish:            "Tool progress: %s\n",
		LangChinese:            "工具进度: %s\n",
		LangTraditionalChinese: "工具進度: %s\n",
		LangJapanese:           "ツール進捗: %s\n",
		LangSpanish:            "Progreso de herramientas: %s\n",
	},
	MsgStatusSessionKey: {
		LangRussian:            "Ключ сессии: `%s`\n",
		LangEnglish:            "Session Key: `%s`\n",
		LangChinese:            "会话 Key: `%s`\n",
		LangTraditionalChinese: "會話 Key: `%s`\n",
		LangJapanese:           "セッションキー: `%s`\n",
		LangSpanish:            "Clave de sesión: `%s`\n",
	},
	MsgStatusAgentSID: {
		LangRussian:            "SID агента: `%s`\n",
		LangEnglish:            "Agent SID: `%s`\n",
		LangChinese:            "Agent SID: `%s`\n",
		LangTraditionalChinese: "Agent SID: `%s`\n",
		LangJapanese:           "Agent SID: `%s`\n",
		LangSpanish:            "Agent SID: `%s`\n",
	},
	MsgStatusUserID: {
		LangRussian:            "ID пользователя: `%s`\n",
		LangEnglish:            "User ID: `%s`\n",
		LangChinese:            "User ID: `%s`\n",
		LangTraditionalChinese: "User ID: `%s`\n",
		LangJapanese:           "ユーザーID: `%s`\n",
		LangSpanish:            "ID de usuario: `%s`\n",
	},
	MsgStatusTaskOutcome: {
		LangRussian:            "Последняя задача `%s`: %s. Доставка: %s",
		LangEnglish:            "Latest task `%s`: %s; delivery: %s",
		LangChinese:            "最近任务 `%s`：%s；送达：%s",
		LangTraditionalChinese: "最近任務 `%s`：%s；送達：%s",
		LangJapanese:           "最新のタスク `%s`: %s、配信: %s",
		LangSpanish:            "Última tarea `%s`: %s; entrega: %s",
	},
	MsgTaskReceived:          {LangRussian: "получена", LangEnglish: "received", LangChinese: "已收到", LangTraditionalChinese: "已收到", LangJapanese: "受信済み", LangSpanish: "recibida"},
	MsgTaskRunning:           {LangRussian: "выполняется", LangEnglish: "running", LangChinese: "运行中", LangTraditionalChinese: "執行中", LangJapanese: "実行中", LangSpanish: "en curso"},
	MsgTaskWaitingApproval:   {LangRussian: "ожидает подтверждения", LangEnglish: "waiting for approval", LangChinese: "待审批", LangTraditionalChinese: "待審批", LangJapanese: "承認待ち", LangSpanish: "esperando aprobación"},
	MsgTaskCompleted:         {LangRussian: "завершена", LangEnglish: "completed", LangChinese: "已完成", LangTraditionalChinese: "已完成", LangJapanese: "完了", LangSpanish: "completada"},
	MsgTaskFailed:            {LangRussian: "ошибка", LangEnglish: "failed", LangChinese: "失败", LangTraditionalChinese: "失敗", LangJapanese: "失敗", LangSpanish: "fallida"},
	MsgTaskUnknown:           {LangRussian: "результат после перезапуска неизвестен", LangEnglish: "unknown after restart", LangChinese: "重启后结果未知", LangTraditionalChinese: "重啟後結果未知", LangJapanese: "再起動後は結果不明", LangSpanish: "resultado desconocido tras reiniciar"},
	MsgDeliveryPending:       {LangRussian: "ожидает отправки", LangEnglish: "pending", LangChinese: "待发送", LangTraditionalChinese: "待傳送", LangJapanese: "保留中", LangSpanish: "pendiente"},
	MsgDeliveryDelivered:     {LangRussian: "принято платформой", LangEnglish: "platform accepted", LangChinese: "平台已接受", LangTraditionalChinese: "平台已接受", LangJapanese: "プラットフォーム受理済み", LangSpanish: "aceptada por la plataforma"},
	MsgDeliveryFailed:        {LangRussian: "ошибка", LangEnglish: "failed", LangChinese: "失败", LangTraditionalChinese: "失敗", LangJapanese: "失敗", LangSpanish: "fallida"},
	MsgDeliveryUnknown:       {LangRussian: "статус неизвестен, перед повторной отправкой проверьте чат", LangEnglish: "unknown; check chat before retrying", LangChinese: "未知，请核对后再重发", LangTraditionalChinese: "未知，請核對後再重發", LangJapanese: "不明。再送前にチャットを確認してください", LangSpanish: "desconocida; comprueba el chat antes de reenviar"},
	MsgDeliveryNotApplicable: {LangRussian: "ответ не предусмотрен", LangEnglish: "no reply intended", LangChinese: "无需回复", LangTraditionalChinese: "無需回覆", LangJapanese: "返信なし", LangSpanish: "sin respuesta prevista"},
	MsgEnabledShort: {
		LangRussian:            "ВКЛ",
		LangEnglish:            "ON",
		LangChinese:            "开启",
		LangTraditionalChinese: "開啟",
		LangJapanese:           "ON",
		LangSpanish:            "Activado",
	},
	MsgDisabledShort: {
		LangRussian:            "ВЫКЛ",
		LangEnglish:            "OFF",
		LangChinese:            "关闭",
		LangTraditionalChinese: "關閉",
		LangJapanese:           "OFF",
		LangSpanish:            "Desactivado",
	},
	MsgModelDefault: {
		LangRussian:            "Текущая модель: (не задана, используется модель агента по умолчанию)\n",
		LangEnglish:            "Current model: (not set, using agent default)\n",
		LangChinese:            "当前模型: (未设置，使用 Agent 默认值)\n",
		LangTraditionalChinese: "當前模型: (未設置，使用 Agent 預設值)\n",
		LangJapanese:           "現在のモデル: (未設定、エージェントのデフォルトを使用)\n",
		LangSpanish:            "Modelo actual: (no configurado, usando predeterminado del agente)\n",
	},
	MsgModelListTitle: {
		LangRussian:            "Доступные модели:\n",
		LangEnglish:            "Available models:\n",
		LangChinese:            "可用模型:\n",
		LangTraditionalChinese: "可用模型:\n",
		LangJapanese:           "利用可能なモデル:\n",
		LangSpanish:            "Modelos disponibles:\n",
	},
	MsgModelUsage: {
		LangRussian:            "Использование: `/model switch <number>` или `/model switch <model_name>`",
		LangEnglish:            "Usage: `/model switch <number>` or `/model switch <model_name>`",
		LangChinese:            "用法: `/model switch <序号>` 或 `/model switch <模型名>`",
		LangTraditionalChinese: "用法: `/model switch <序號>` 或 `/model switch <模型名>`",
		LangJapanese:           "使い方: `/model switch <番号>` または `/model switch <モデル名>`",
		LangSpanish:            "Uso: `/model switch <número>` o `/model switch <nombre_modelo>`",
	},
	MsgReasoningDefault: {
		LangRussian:            "Текущий уровень рассуждений: (не задан, используется значение по умолчанию)\n",
		LangEnglish:            "Current reasoning effort: (not set, using default)\n",
		LangChinese:            "当前推理强度: (未设置，使用默认值)\n",
		LangTraditionalChinese: "當前推理強度: (未設定，使用預設值)\n",
		LangJapanese:           "現在の推論強度: (未設定、デフォルトを使用)\n",
		LangSpanish:            "Esfuerzo de razonamiento actual: (no configurado, usando el valor predeterminado)\n",
	},
	MsgReasoningListTitle: {
		LangRussian:            "Доступные уровни рассуждений:\n",
		LangEnglish:            "Available reasoning levels:\n",
		LangChinese:            "可用推理强度:\n",
		LangTraditionalChinese: "可用推理強度:\n",
		LangJapanese:           "利用可能な推論強度:\n",
		LangSpanish:            "Niveles de razonamiento disponibles:\n",
	},
	MsgReasoningUsage: {
		LangRussian:            "Использование: `/reasoning <number>` или `/reasoning <%s>`",
		LangEnglish:            "Usage: `/reasoning <number>` or `/reasoning <%s>`",
		LangChinese:            "用法: `/reasoning <序号>` 或 `/reasoning <%s>`",
		LangTraditionalChinese: "用法: `/reasoning <序號>` 或 `/reasoning <%s>`",
		LangJapanese:           "使い方: `/reasoning <番号>` または `/reasoning <%s>`",
		LangSpanish:            "Uso: `/reasoning <número>` o `/reasoning <%s>`",
	},
	MsgModeUsage: {
		LangRussian:            "\nДля переключения используйте `/mode <name>`.\nДоступны: %s",
		LangEnglish:            "\nUse `/mode <name>` to switch.\nAvailable: %s",
		LangChinese:            "\n使用 `/mode <名称>` 切换模式\n可用值: %s",
		LangTraditionalChinese: "\n使用 `/mode <名稱>` 切換模式\n可用值: %s",
		LangJapanese:           "\n`/mode <名前>` で切り替え\n選択肢: %s",
		LangSpanish:            "\nUse `/mode <nombre>` para cambiar.\nDisponibles: %s",
	},
	MsgLangSelectPlaceholder: {
		LangRussian: "Выберите язык",
		LangEnglish: "Select language", LangChinese: "选择语言", LangTraditionalChinese: "選擇語言",
		LangJapanese: "言語を選択", LangSpanish: "Seleccionar idioma",
	},
	MsgModelSelectPlaceholder: {
		LangRussian: "Выберите модель",
		LangEnglish: "Select model", LangChinese: "选择模型", LangTraditionalChinese: "選擇模型",
		LangJapanese: "モデルを選択", LangSpanish: "Seleccionar modelo",
	},
	MsgReasoningSelectPlaceholder: {
		LangRussian: "Выберите уровень рассуждений",
		LangEnglish: "Select reasoning level", LangChinese: "选择推理强度", LangTraditionalChinese: "選擇推理強度",
		LangJapanese: "推論強度を選択", LangSpanish: "Seleccionar nivel de razonamiento",
	},
	MsgModeSelectPlaceholder: {
		LangRussian: "Выберите режим",
		LangEnglish: "Select mode", LangChinese: "选择模式", LangTraditionalChinese: "選擇模式",
		LangJapanese: "モードを選択", LangSpanish: "Seleccionar modo",
	},
	MsgProviderSelectPlaceholder: {
		LangRussian: "Выберите провайдера",
		LangEnglish: "Select provider", LangChinese: "选择 Provider", LangTraditionalChinese: "選擇 Provider",
		LangJapanese: "プロバイダーを選択", LangSpanish: "Seleccionar proveedor",
	},
	MsgProviderClearOption: {
		LangRussian: "Не использовать провайдера",
		LangEnglish: "Do not use provider", LangChinese: "不使用服务商", LangTraditionalChinese: "不使用服務商",
		LangJapanese: "プロバイダーを使用しない", LangSpanish: "No usar proveedor",
	},
	MsgCardBack: {
		LangRussian: "← Назад",
		LangEnglish: "← Back", LangChinese: "← 返回", LangTraditionalChinese: "← 返回",
		LangJapanese: "← 戻る", LangSpanish: "← Volver",
	},
	MsgCardPrev: {
		LangRussian: "← Предыдущая",
		LangEnglish: "← Prev", LangChinese: "← 上一页", LangTraditionalChinese: "← 上一頁",
		LangJapanese: "← 前へ", LangSpanish: "← Anterior",
	},
	MsgCardNext: {
		LangRussian: "Следующая →",
		LangEnglish: "Next →", LangChinese: "下一页 →", LangTraditionalChinese: "下一頁 →",
		LangJapanese: "次へ →", LangSpanish: "Siguiente →",
	},
	MsgCardTitleStatus: {
		LangRussian: "Состояние cc-connect",
		LangEnglish: "cc-connect Status", LangChinese: "cc-connect 状态", LangTraditionalChinese: "cc-connect 狀態",
		LangJapanese: "cc-connect ステータス", LangSpanish: "Estado de cc-connect",
	},
	MsgCardTitleLanguage: {
		LangRussian: "Язык",
		LangEnglish: "Language", LangChinese: "语言", LangTraditionalChinese: "語言",
		LangJapanese: "言語", LangSpanish: "Idioma",
	},
	MsgCardTitleModel: {
		LangRussian: "Модель",
		LangEnglish: "Model", LangChinese: "模型", LangTraditionalChinese: "模型",
		LangJapanese: "モデル", LangSpanish: "Modelo",
	},
	MsgCardTitleReasoning: {
		LangRussian: "Рассуждения",
		LangEnglish: "Reasoning", LangChinese: "推理强度", LangTraditionalChinese: "推理強度",
		LangJapanese: "推論強度", LangSpanish: "Razonamiento",
	},
	MsgCardTitleMode: {
		LangRussian: "Режим разрешений",
		LangEnglish: "Permission Mode", LangChinese: "权限模式", LangTraditionalChinese: "權限模式",
		LangJapanese: "権限モード", LangSpanish: "Modo de permisos",
	},
	MsgCardTitleSessions: {
		LangRussian: "Сессии %s (%d)",
		LangEnglish: "%s Sessions (%d)", LangChinese: "%s 会话列表 (%d)", LangTraditionalChinese: "%s 會話列表 (%d)",
		LangJapanese: "%s セッション (%d)", LangSpanish: "Sesiones de %s (%d)",
	},
	MsgCardTitleSessionsPaged: {
		LangRussian: "Сессии %s (%d) — %d/%d",
		LangEnglish: "%s Sessions (%d) — %d/%d", LangChinese: "%s 会话列表 (%d) · 第 %d/%d 页", LangTraditionalChinese: "%s 會話列表 (%d) · 第 %d/%d 頁",
		LangJapanese: "%s セッション (%d) · %d/%d ページ", LangSpanish: "Sesiones de %s (%d) · Página %d/%d",
	},
	MsgCardTitleCurrentSession: {
		LangRussian: "Текущая сессия",
		LangEnglish: "Current Session", LangChinese: "当前会话", LangTraditionalChinese: "當前會話",
		LangJapanese: "現在のセッション", LangSpanish: "Sesión actual",
	},
	MsgCardTitleHistory: {
		LangRussian: "История",
		LangEnglish: "History", LangChinese: "历史记录", LangTraditionalChinese: "歷史記錄",
		LangJapanese: "履歴", LangSpanish: "Historial",
	},
	MsgCardTitleHistoryLast: {
		LangRussian: "История (последние %d)",
		LangEnglish: "History (last %d)", LangChinese: "历史记录（最近 %d 条）", LangTraditionalChinese: "歷史記錄（最近 %d 條）",
		LangJapanese: "履歴（直近 %d 件）", LangSpanish: "Historial (últimos %d)",
	},
	MsgCardTitleProvider: {
		LangRussian: "Провайдер",
		LangEnglish: "Provider", LangChinese: "Provider", LangTraditionalChinese: "Provider",
		LangJapanese: "プロバイダー", LangSpanish: "Proveedor",
	},
	MsgCardTitleCron: {
		LangRussian: "Планировщик cron",
		LangEnglish: "Cron", LangChinese: "定时任务", LangTraditionalChinese: "定時任務",
		LangJapanese: "スケジュールタスク", LangSpanish: "Tareas programadas",
	},
	MsgCardTitleHeartbeat: {
		LangRussian: "Периодический запуск",
		LangEnglish: "Heartbeat", LangChinese: "心跳", LangTraditionalChinese: "心跳",
		LangJapanese: "ハートビート", LangSpanish: "Heartbeat",
	},
	MsgCardTitleCommands: {
		LangRussian: "Команды",
		LangEnglish: "Commands", LangChinese: "命令", LangTraditionalChinese: "命令",
		LangJapanese: "コマンド", LangSpanish: "Comandos",
	},
	MsgCardTitleAlias: {
		LangRussian: "Псевдонимы",
		LangEnglish: "Alias", LangChinese: "别名", LangTraditionalChinese: "別名",
		LangJapanese: "エイリアス", LangSpanish: "Alias",
	},
	MsgCardTitleConfig: {
		LangRussian: "Настройки",
		LangEnglish: "Config", LangChinese: "配置", LangTraditionalChinese: "配置",
		LangJapanese: "設定", LangSpanish: "Configuración",
	},
	MsgCardTitleSkills: {
		LangRussian: "Навыки",
		LangEnglish: "Skills", LangChinese: "Skills", LangTraditionalChinese: "Skills",
		LangJapanese: "スキル", LangSpanish: "Skills",
	},
	MsgCardTitleDoctor: {
		LangRussian: "Диагностика",
		LangEnglish: "Doctor", LangChinese: "系统诊断", LangTraditionalChinese: "系統診斷",
		LangJapanese: "診断", LangSpanish: "Diagnóstico",
	},
	MsgCardTitleVersion: {
		LangRussian: "Версия",
		LangEnglish: "Version", LangChinese: "版本", LangTraditionalChinese: "版本",
		LangJapanese: "バージョン", LangSpanish: "Versión",
	},
	MsgCardTitleUpgrade: {
		LangRussian: "Обновление",
		LangEnglish: "Upgrade", LangChinese: "升级", LangTraditionalChinese: "升級",
		LangJapanese: "アップグレード", LangSpanish: "Actualización",
	},
	MsgListItem: {
		LangRussian:            "%s **%d.** %s · сообщений: **%d** · %s",
		LangEnglish:            "%s **%d.** %s · **%d** msgs · %s",
		LangChinese:            "%s **%d.** %s · **%d** 条消息 · %s",
		LangTraditionalChinese: "%s **%d.** %s · **%d** 則訊息 · %s",
		LangJapanese:           "%s **%d.** %s · **%d** 件のメッセージ · %s",
		LangSpanish:            "%s **%d.** %s · **%d** mensajes · %s",
	},
	MsgListEmptySummary: {
		LangRussian: "(пусто)",
		LangEnglish: "(empty)", LangChinese: "（空）", LangTraditionalChinese: "（空）",
		LangJapanese: "（空）", LangSpanish: "(vacío)",
	},
	MsgCronIDLabel: {
		LangRussian: "ID: %s\n",
		LangEnglish: "ID: %s\n", LangChinese: "ID：%s\n", LangTraditionalChinese: "ID：%s\n",
		LangJapanese: "ID: %s\n", LangSpanish: "ID: %s\n",
	},
	MsgCronFailedSuffix: {
		LangRussian: " (ошибка: %s)",
		LangEnglish: " (failed: %s)", LangChinese: "（失败：%s）", LangTraditionalChinese: "（失敗：%s）",
		LangJapanese: "（失敗: %s）", LangSpanish: " (falló: %s)",
	},
	MsgCommandsTagAgent: {
		LangRussian: " [агент]",
		LangEnglish: " [agent]", LangChinese: " [代理]", LangTraditionalChinese: " [代理]",
		LangJapanese: " [エージェント]", LangSpanish: " [agente]",
	},
	MsgCommandsTagShell: {
		LangRussian: " [оболочка]",
		LangEnglish: " [shell]", LangChinese: " [终端]", LangTraditionalChinese: " [終端]",
		LangJapanese: " [シェル]", LangSpanish: " [shell]",
	},
	MsgUpgradeTimeoutSuffix: {
		LangRussian: " (время ожидания истекло)",
		LangEnglish: " (timeout)", LangChinese: "（超时）", LangTraditionalChinese: "（逾時）",
		LangJapanese: "（タイムアウト）", LangSpanish: " (tiempo de espera agotado)",
	},
	MsgCronScheduleLabel: {
		LangRussian:            "Расписание: %s `%s`\n",
		LangEnglish:            "Schedule: %s `%s`\n",
		LangChinese:            "调度: %s `%s`\n",
		LangTraditionalChinese: "調度: %s `%s`\n",
		LangJapanese:           "スケジュール: %s `%s`\n",
		LangSpanish:            "Programación: %s `%s`\n",
	},
	MsgCronNextRunLabel: {
		LangRussian:            "Следующий запуск: %s\n",
		LangEnglish:            "Next run: %s\n",
		LangChinese:            "下次执行: %s\n",
		LangTraditionalChinese: "下次執行: %s\n",
		LangJapanese:           "次回実行: %s\n",
		LangSpanish:            "Próxima ejecución: %s\n",
	},
	MsgCronLastRunLabel: {
		LangRussian:            "Последний запуск: %s",
		LangEnglish:            "Last run: %s",
		LangChinese:            "上次执行: %s",
		LangTraditionalChinese: "上次執行: %s",
		LangJapanese:           "前回実行: %s",
		LangSpanish:            "Última ejecución: %s",
	},
	MsgPermBtnAllow: {
		LangRussian:            "Разрешить",
		LangEnglish:            "Allow",
		LangChinese:            "允许",
		LangTraditionalChinese: "允許",
		LangJapanese:           "許可",
		LangSpanish:            "Permitir",
	},
	MsgPermBtnDeny: {
		LangRussian:            "Отклонить",
		LangEnglish:            "Deny",
		LangChinese:            "拒绝",
		LangTraditionalChinese: "拒絕",
		LangJapanese:           "拒否",
		LangSpanish:            "Denegar",
	},
	MsgPermBtnAllowAll: {
		LangRussian:            "Авторазрешение",
		LangEnglish:            "Allow All (this session)",
		LangChinese:            "允许所有 (本次会话)",
		LangTraditionalChinese: "允許所有 (本次會話)",
		LangJapanese:           "すべて許可 (このセッション)",
		LangSpanish:            "Permitir todo (esta sesión)",
	},
	MsgPermCardTitle: {
		LangRussian:            "Запрос разрешения",
		LangEnglish:            "Permission Request",
		LangChinese:            "权限请求",
		LangTraditionalChinese: "權限請求",
		LangJapanese:           "権限リクエスト",
		LangSpanish:            "Solicitud de permiso",
	},
	MsgPermCardBody: {
		LangRussian:            "Агент хочет использовать **%s**:\n\n```\n%s\n```",
		LangEnglish:            "Agent wants to use **%s**:\n\n```\n%s\n```",
		LangChinese:            "Agent 想要使用 **%s**:\n\n```\n%s\n```",
		LangTraditionalChinese: "Agent 想要使用 **%s**:\n\n```\n%s\n```",
		LangJapanese:           "エージェントが **%s** を使用しようとしています:\n\n```\n%s\n```",
		LangSpanish:            "El agente quiere usar **%s**:\n\n```\n%s\n```",
	},
	MsgPermCardNote: {
		LangRussian:            "«Авторазрешение» одобряет последующие запросы разрешений до конца сессии. Если кнопки не работают, ответьте: разрешить / отклонить / разрешить всё.",
		LangEnglish:            "If buttons are unresponsive, reply: allow / deny / allow all",
		LangChinese:            "如果按钮无响应，请直接回复：允许 / 拒绝 / 允许所有",
		LangTraditionalChinese: "若按鈕無回應，請直接回覆：允許 / 拒絕 / 允許所有",
		LangJapanese:           "ボタンが反応しない場合は直接返信: allow / deny / allow all",
		LangSpanish:            "Si los botones no responden, responda: allow / deny / allow all",
	},
	MsgAskQuestionTitle: {
		LangRussian:            "Вопрос агента",
		LangEnglish:            "Agent Question",
		LangChinese:            "Agent 提问",
		LangTraditionalChinese: "Agent 提問",
		LangJapanese:           "エージェントの質問",
		LangSpanish:            "Pregunta del agente",
	},
	MsgAskQuestionNote: {
		LangRussian:            "Если кнопки не работают, ответьте номером варианта (например, 1) или напишите свой ответ",
		LangEnglish:            "If buttons are unresponsive, reply with the option number (e.g. 1) or type your answer",
		LangChinese:            "如果按钮无响应，请回复选项编号（如 1）或直接输入你的回答",
		LangTraditionalChinese: "若按鈕無回應，請回覆選項編號（如 1）或直接輸入你的回答",
		LangJapanese:           "ボタンが反応しない場合は、番号（例: 1）で返信するか、直接回答を入力してください",
		LangSpanish:            "Si los botones no responden, responda con el número de opción (ej. 1) o escriba su respuesta",
	},
	MsgAskQuestionNoteMulti: {
		LangRussian:            "Ответьте номерами вариантов через запятую (например, 1,3) или напишите свой ответ",
		LangEnglish:            "Reply with comma-separated option numbers (e.g. 1,3) or type your answer",
		LangChinese:            "请回复逗号分隔的选项编号（如 1,3）或直接输入你的回答",
		LangTraditionalChinese: "請回覆逗號分隔的選項編號（如 1,3）或直接輸入你的回答",
		LangJapanese:           "カンマ区切りの番号（例: 1,3）で返信するか、直接回答を入力してください",
		LangSpanish:            "Responda con los números de opción separados por comas (ej. 1,3) o escriba su respuesta",
	},
	MsgAskQuestionCustomInput: {
		LangRussian:            "Введите свой ответ в чате. Выбор этого пункта не отправляет ответ.",
		LangEnglish:            "Type your custom answer in chat; choosing this option does not submit it.",
		LangChinese:            "请在聊天中输入自定义回答；选择此项不会直接提交。",
		LangTraditionalChinese: "請在聊天中輸入自訂回答；選擇此項不會直接提交。",
		LangJapanese:           "カスタム回答をチャットに入力してください。この選択肢だけでは送信されません。",
		LangSpanish:            "Escriba su respuesta personalizada en el chat; elegir esta opción no la envía.",
	},
	MsgAskQuestionQuoteNote: {
		LangEnglish:            "Quote this question and @mention the bot to answer. You may enter an option number or your own answer.",
		LangChinese:            "请引用本条追问并 @机器人回答，可输入选项编号或直接填写答案。",
		LangTraditionalChinese: "請引用本則追問並 @機器人回答，可輸入選項編號或直接填寫答案。",
		LangJapanese:           "この質問を引用し、ボットを @メンションして、選択肢の番号または回答を入力してください。",
		LangSpanish:            "Cite esta pregunta y mencione al bot con @ para responder con un número de opción o su propia respuesta.",
	},
	MsgAskQuestionMulti: {
		LangRussian:            " (можно выбрать несколько вариантов через запятую)",
		LangEnglish:            " (multiple selections allowed, separate with commas)",
		LangChinese:            "（可多选，用逗号分隔）",
		LangTraditionalChinese: "（可多選，用逗號分隔）",
		LangJapanese:           "（複数選択可、カンマで区切る）",
		LangSpanish:            " (selección múltiple permitida, separe con comas)",
	},
	MsgAskQuestionPrompt: {
		LangRussian:            "❓ **%s**\n\n%s\n\nОтветьте номером варианта или напишите свой ответ.",
		LangEnglish:            "❓ **%s**\n\n%s\n\nReply with the option number or type your answer.",
		LangChinese:            "❓ **%s**\n\n%s\n\n请回复选项编号或直接输入你的回答。",
		LangTraditionalChinese: "❓ **%s**\n\n%s\n\n請回覆選項編號或直接輸入你的回答。",
		LangJapanese:           "❓ **%s**\n\n%s\n\n番号で返信するか、回答を直接入力してください。",
		LangSpanish:            "❓ **%s**\n\n%s\n\nResponda con el número de opción o escriba su respuesta.",
	},
	MsgAskQuestionAnswered: {
		LangRussian:            "Ответ",
		LangEnglish:            "Answer",
		LangChinese:            "已回答",
		LangTraditionalChinese: "已回答",
		LangJapanese:           "回答済み",
		LangSpanish:            "Respondido",
	},
	MsgAskQuestionStale: {
		LangRussian:            "⚠️ На этот вопрос уже ответили или он больше неактивен. Ответ не отправлен агенту.",
		LangEnglish:            "⚠️ That question was already answered or is no longer active, so this answer was not sent to the agent.",
		LangChinese:            "⚠️ 这个问题已经回答过了或已失效，这次的回答没有发给 agent。",
		LangTraditionalChinese: "⚠️ 這個問題已經回答過了或已失效，這次的回答沒有發給 agent。",
		LangJapanese:           "⚠️ この質問は回答済みか無効になっているため、この回答はエージェントに送信されませんでした。",
		LangSpanish:            "⚠️ Esa pregunta ya se respondió o ya no está activa, así que esta respuesta no se envió al agente.",
	},
	MsgCommandsTitle: {
		LangRussian:            "🔧 **Пользовательские команды** (%d)\n\n",
		LangEnglish:            "🔧 **Custom Commands** (%d)\n\n",
		LangChinese:            "🔧 **自定义命令** (%d)\n\n",
		LangTraditionalChinese: "🔧 **自訂命令** (%d)\n\n",
		LangJapanese:           "🔧 **カスタムコマンド** (%d)\n\n",
		LangSpanish:            "🔧 **Comandos personalizados** (%d)\n\n",
	},
	MsgCommandsEmpty: {
		LangRussian:            "Пользовательские команды не настроены.\n\nИспользуйте `/commands add <name> <prompt>` или добавьте `[[commands]]` в config.toml.",
		LangEnglish:            "No custom commands configured.\n\nUse `/commands add <name> <prompt>` or add `[[commands]]` in config.toml.",
		LangChinese:            "未配置自定义命令。\n\n使用 `/commands add <名称> <prompt>` 添加，或在 config.toml 中配置 `[[commands]]`。",
		LangTraditionalChinese: "未配置自訂命令。\n\n使用 `/commands add <名稱> <prompt>` 新增，或在 config.toml 中配置 `[[commands]]`。",
		LangJapanese:           "カスタムコマンドが設定されていません。\n\n`/commands add <名前> <プロンプト>` で追加するか、config.toml に `[[commands]]` を追加してください。",
		LangSpanish:            "No hay comandos personalizados configurados.\n\nUse `/commands add <nombre> <prompt>` o agregue `[[commands]]` en config.toml.",
	},
	MsgCommandsHint: {
		LangRussian:            "Для запуска введите `/<name> [args]`.\n`/commands add <name> <prompt>` — добавить команду с запросом\n`/commands addexec <name> <shell>` — добавить команду оболочки\n`/commands del <name>` — удалить",
		LangEnglish:            "Type `/<name> [args]` to use.\n`/commands add <name> <prompt>` to add prompt command\n`/commands addexec <name> <shell>` to add exec command\n`/commands del <name>` to remove",
		LangChinese:            "输入 `/<名称> [参数]` 使用。\n`/commands add <名称> <prompt>` 添加 prompt 命令\n`/commands addexec <名称> <shell命令>` 添加 exec 命令\n`/commands del <名称>` 删除",
		LangTraditionalChinese: "輸入 `/<名稱> [參數]` 使用。\n`/commands add <名稱> <prompt>` 新增 prompt 命令\n`/commands addexec <名稱> <shell命令>` 新增 exec 命令\n`/commands del <名稱>` 刪除",
		LangJapanese:           "`/<名前> [引数]` で使用。\n`/commands add <名前> <プロンプト>` プロンプトコマンド追加\n`/commands addexec <名前> <シェルコマンド>` execコマンド追加\n`/commands del <名前>` 削除",
		LangSpanish:            "Escriba `/<nombre> [args]` para usar.\n`/commands add <nombre> <prompt>` agregar comando prompt\n`/commands addexec <nombre> <shell>` agregar comando exec\n`/commands del <nombre>` eliminar",
	},
	MsgCommandsUsage: {
		LangRussian:            "Использование:\n`/commands` — список пользовательских команд\n`/commands add <name> <prompt>` — добавить команду с запросом\n`/commands addexec <name> <shell>` — добавить команду оболочки\n`/commands del <name>` — удалить команду",
		LangEnglish:            "Usage:\n`/commands` — list all custom commands\n`/commands add <name> <prompt>` — add prompt command\n`/commands addexec <name> <shell>` — add exec command\n`/commands del <name>` — remove a command",
		LangChinese:            "用法：\n`/commands` — 列出所有自定义命令\n`/commands add <名称> <prompt>` — 添加 prompt 命令\n`/commands addexec <名称> <shell命令>` — 添加 exec 命令\n`/commands del <名称>` — 删除命令",
		LangTraditionalChinese: "用法：\n`/commands` — 列出所有自訂命令\n`/commands add <名稱> <prompt>` — 新增 prompt 命令\n`/commands addexec <名稱> <shell命令>` — 新增 exec 命令\n`/commands del <名稱>` — 刪除命令",
		LangJapanese:           "使い方:\n`/commands` — カスタムコマンド一覧\n`/commands add <名前> <プロンプト>` — プロンプトコマンド追加\n`/commands addexec <名前> <シェルコマンド>` — execコマンド追加\n`/commands del <名前>` — コマンド削除",
		LangSpanish:            "Uso:\n`/commands` — listar comandos personalizados\n`/commands add <nombre> <prompt>` — agregar comando prompt\n`/commands addexec <nombre> <shell>` — agregar comando exec\n`/commands del <nombre>` — eliminar comando",
	},
	MsgCommandsAddUsage: {
		LangRussian:            "Использование: `/commands add <name> <prompt template>`\n\nПример: `/commands add finduser Найди в базе данных пользователя «{{1}}»`",
		LangEnglish:            "Usage: `/commands add <name> <prompt template>`\n\nExample: `/commands add finduser Search the database for user「{{1}}」`",
		LangChinese:            "用法：`/commands add <名称> <prompt 模板>`\n\n示例：`/commands add finduser 在数据库中查找用户「{{1}}」`",
		LangTraditionalChinese: "用法：`/commands add <名稱> <prompt 模板>`\n\n範例：`/commands add finduser 在資料庫中查找用戶「{{1}}」`",
		LangJapanese:           "使い方: `/commands add <名前> <プロンプトテンプレート>`\n\n例: `/commands add finduser データベースでユーザー「{{1}}」を検索`",
		LangSpanish:            "Uso: `/commands add <nombre> <plantilla prompt>`\n\nEjemplo: `/commands add finduser Buscar en la base de datos al usuario「{{1}}」`",
	},
	MsgCommandsAddExecUsage: {
		LangRussian:            "Использование: `/commands addexec <name> <shell command>`\n         `/commands addexec --work-dir <dir> <name> <shell command>`\n\nПримеры:\n`/commands addexec push git push`\n`/commands addexec status git status {{args}}`",
		LangEnglish:            "Usage: `/commands addexec <name> <shell command>`\n         `/commands addexec --work-dir <dir> <name> <shell command>`\n\nExamples:\n`/commands addexec push git push`\n`/commands addexec status git status {{args}}`",
		LangChinese:            "用法：`/commands addexec <名称> <shell 命令>`\n      `/commands addexec --work-dir <目录> <名称> <shell 命令>`\n\n示例：\n`/commands addexec push git push`\n`/commands addexec status git status {{args}}`",
		LangTraditionalChinese: "用法：`/commands addexec <名稱> <shell 命令>`\n      `/commands addexec --work-dir <目錄> <名稱> <shell 命令>`\n\n範例：\n`/commands addexec push git push`\n`/commands addexec status git status {{args}}`",
		LangJapanese:           "使い方: `/commands addexec <名前> <シェルコマンド>`\n         `/commands addexec --work-dir <ディレクトリ> <名前> <シェルコマンド>`\n\n例:\n`/commands addexec push git push`\n`/commands addexec status git status {{args}}`",
		LangSpanish:            "Uso: `/commands addexec <nombre> <comando shell>`\n      `/commands addexec --work-dir <dir> <nombre> <comando shell>`\n\nEjemplos:\n`/commands addexec push git push`\n`/commands addexec status git status {{args}}`",
	},
	MsgCommandsAdded: {
		LangRussian:            "✅ Команда `/%s` добавлена.\nЗапрос: %s",
		LangEnglish:            "✅ Command `/%s` added.\nPrompt: %s",
		LangChinese:            "✅ 命令 `/%s` 已添加。\nPrompt: %s",
		LangTraditionalChinese: "✅ 命令 `/%s` 已新增。\nPrompt: %s",
		LangJapanese:           "✅ コマンド `/%s` を追加しました。\nプロンプト: %s",
		LangSpanish:            "✅ Comando `/%s` agregado.\nPrompt: %s",
	},
	MsgCommandsAddExists: {
		LangRussian:            "❌ Команда `/%s` уже существует. Сначала удалите её через `/commands del %s`.",
		LangEnglish:            "❌ Command `/%s` already exists. Remove it first with `/commands del %s`.",
		LangChinese:            "❌ 命令 `/%s` 已存在。请先使用 `/commands del %s` 删除。",
		LangTraditionalChinese: "❌ 命令 `/%s` 已存在。請先使用 `/commands del %s` 刪除。",
		LangJapanese:           "❌ コマンド `/%s` は既に存在します。`/commands del %s` で削除してから追加してください。",
		LangSpanish:            "❌ El comando `/%s` ya existe. Elimínelo primero con `/commands del %s`.",
	},
	MsgCommandsDelUsage: {
		LangRussian:            "Использование: `/commands del <name>`",
		LangEnglish:            "Usage: `/commands del <name>`",
		LangChinese:            "用法：`/commands del <名称>`",
		LangTraditionalChinese: "用法：`/commands del <名稱>`",
		LangJapanese:           "使い方: `/commands del <名前>`",
		LangSpanish:            "Uso: `/commands del <nombre>`",
	},
	MsgCommandsDeleted: {
		LangRussian:            "✅ Команда `/%s` удалена.",
		LangEnglish:            "✅ Command `/%s` removed.",
		LangChinese:            "✅ 命令 `/%s` 已删除。",
		LangTraditionalChinese: "✅ 命令 `/%s` 已刪除。",
		LangJapanese:           "✅ コマンド `/%s` を削除しました。",
		LangSpanish:            "✅ Comando `/%s` eliminado.",
	},
	MsgCommandsNotFound: {
		LangRussian:            "❌ Команда `/%s` не найдена. Используйте `/commands`, чтобы увидеть доступные команды.",
		LangEnglish:            "❌ Command `/%s` not found. Use `/commands` to see available commands.",
		LangChinese:            "❌ 命令 `/%s` 未找到。使用 `/commands` 查看可用命令。",
		LangTraditionalChinese: "❌ 命令 `/%s` 未找到。使用 `/commands` 查看可用命令。",
		LangJapanese:           "❌ コマンド `/%s` が見つかりません。`/commands` で一覧を確認してください。",
		LangSpanish:            "❌ Comando `/%s` no encontrado. Use `/commands` para ver los comandos disponibles.",
	},
	MsgCommandsExecAdded: {
		LangRussian:            "✅ Команда оболочки `/%s` добавлена.\nКоманда: %s",
		LangEnglish:            "✅ Exec command `/%s` added.\nCommand: %s",
		LangChinese:            "✅ Exec 命令 `/%s` 已添加。\n命令: %s",
		LangTraditionalChinese: "✅ Exec 命令 `/%s` 已新增。\n命令: %s",
		LangJapanese:           "✅ Exec コマンド `/%s` を追加しました。\nコマンド: %s",
		LangSpanish:            "✅ Comando exec `/%s` agregado.\nComando: %s",
	},
	MsgCommandExecTimeout: {
		LangRussian:            "⏱️ Время выполнения команды `/%s` истекло (лимит: 60 с).",
		LangEnglish:            "⏱️ Command `/%s` timed out (60s limit).",
		LangChinese:            "⏱️ 命令 `/%s` 超时（60秒限制）。",
		LangTraditionalChinese: "⏱️ 命令 `/%s` 超時（60秒限制）。",
		LangJapanese:           "⏱️ コマンド `/%s` がタイムアウトしました（60秒制限）。",
		LangSpanish:            "⏱️ Comando `/%s` agotó el tiempo (límite 60s).",
	},
	MsgCommandExecError: {
		LangRussian:            "❌ Команда `/%s` завершилась с ошибкой:\n%s",
		LangEnglish:            "❌ Command `/%s` failed:\n%s",
		LangChinese:            "❌ 命令 `/%s` 执行失败：\n%s",
		LangTraditionalChinese: "❌ 命令 `/%s` 執行失敗：\n%s",
		LangJapanese:           "❌ コマンド `/%s` が失敗しました：\n%s",
		LangSpanish:            "❌ Comando `/%s` falló:\n%s",
	},
	MsgCommandExecSuccess: {
		LangRussian:            "✅ Команда выполнена успешно (без вывода).",
		LangEnglish:            "✅ Command executed successfully (no output).",
		LangChinese:            "✅ 命令执行成功（无输出）。",
		LangTraditionalChinese: "✅ 命令執行成功（無輸出）。",
		LangJapanese:           "✅ コマンドが正常に実行されました（出力なし）。",
		LangSpanish:            "✅ Comando ejecutado exitosamente (sin salida).",
	},
	MsgSkillsTitle: {
		LangRussian:            "📋 Доступные навыки (%s) — всего: %d\n\n",
		LangEnglish:            "📋 Available Skills (%s) — %d skill(s)\n\n",
		LangChinese:            "📋 可用 Skills (%s) — %d 个\n\n",
		LangTraditionalChinese: "📋 可用 Skills (%s) — %d 個\n\n",
		LangJapanese:           "📋 利用可能なスキル (%s) — %d 個\n\n",
		LangSpanish:            "📋 Skills disponibles (%s) — %d skill(s)\n\n",
	},
	MsgSkillsEmpty: {
		LangRussian:            "Навыки не найдены.\nПоиск навыков выполняется в каталогах агента (например, .claude/skills/<name>/SKILL.md).",
		LangEnglish:            "No skills found.\nSkills are discovered from agent directories (e.g. .claude/skills/<name>/SKILL.md).",
		LangChinese:            "未发现任何 Skill。\nSkill 从 Agent 目录自动发现（如 .claude/skills/<name>/SKILL.md）。",
		LangTraditionalChinese: "未發現任何 Skill。\nSkill 從 Agent 目錄自動發現（如 .claude/skills/<name>/SKILL.md）。",
		LangJapanese:           "スキルが見つかりません。\nスキルはエージェントのディレクトリから自動検出されます（例: .claude/skills/<name>/SKILL.md）。",
		LangSpanish:            "No se encontraron skills.\nLos skills se descubren de los directorios del agente (ej. .claude/skills/<name>/SKILL.md).",
	},
	MsgSkillsHint: {
		LangRussian:            "Использование: /<skill-name> [args...] — вызвать навык.",
		LangEnglish:            "Usage: /<skill-name> [args...] to invoke a skill.",
		LangChinese:            "用法：/<skill名称> [参数...] 来调用 Skill。",
		LangTraditionalChinese: "用法：/<skill名稱> [參數...] 來調用 Skill。",
		LangJapanese:           "使い方：/<スキル名> [引数...] でスキルを実行します。",
		LangSpanish:            "Uso: /<nombre-skill> [args...] para invocar un skill.",
	},
	MsgSkillsTelegramMenuHint: {
		LangRussian:            "Меню команд Telegram заполнено, поэтому команды навыков в нём не отображаются. Их можно вызвать вручную: /<skill-name>.",
		LangEnglish:            "Telegram's command menu is full, so skill commands are not listed there. You can still invoke them by typing /<skill-name> manually.",
		LangChinese:            "Telegram 的命令菜单已满，因此 Skill 不会显示在那里。你仍然可以手动输入 /<skill名称> 来调用它们。",
		LangTraditionalChinese: "Telegram 的命令選單已滿，因此 Skill 不會顯示在那裡。你仍然可以手動輸入 /<skill名稱> 來調用它們。",
		LangJapanese:           "Telegram のコマンドメニューがいっぱいのため、スキルコマンドはそこに表示されません。手動で /<スキル名> と入力すれば実行できます。",
		LangSpanish:            "El menú de comandos de Telegram está lleno, así que los skills no aparecen allí. Aun así puedes invocarlos escribiendo /<nombre-skill> manualmente.",
	},

	MsgConfigTitle: {
		LangRussian:            "⚙️ **Настройки во время работы**\n\n",
		LangEnglish:            "⚙️ **Runtime Configuration**\n\n",
		LangChinese:            "⚙️ **运行时配置**\n\n",
		LangTraditionalChinese: "⚙️ **執行階段配置**\n\n",
		LangJapanese:           "⚙️ **ランタイム設定**\n\n",
		LangSpanish:            "⚙️ **Configuración en tiempo de ejecución**\n\n",
	},
	MsgConfigHint: {
		LangRussian: "Использование:\n`/config` — показать все настройки\n`/config thinking_max_len 200` — изменить\n`/config get thinking_max_len` — посмотреть одну настройку\n\nЗначение `0` отключает обрезку текста.",
		LangEnglish: "Usage:\n" +
			"`/config` — show all\n" +
			"`/config thinking_max_len 200` — update\n" +
			"`/config get thinking_max_len` — view single\n\n" +
			"Set to `0` to disable truncation.",
		LangChinese: "用法：\n" +
			"`/config` — 查看所有配置\n" +
			"`/config thinking_max_len 200` — 修改配置\n" +
			"`/config get thinking_max_len` — 查看单项\n\n" +
			"设为 `0` 表示不截断。",
		LangTraditionalChinese: "用法：\n" +
			"`/config` — 查看所有配置\n" +
			"`/config thinking_max_len 200` — 修改配置\n" +
			"`/config get thinking_max_len` — 查看單項\n\n" +
			"設為 `0` 表示不截斷。",
		LangJapanese: "使い方:\n" +
			"`/config` — 全設定を表示\n" +
			"`/config thinking_max_len 200` — 変更\n" +
			"`/config get thinking_max_len` — 単一確認\n\n" +
			"`0` = 切り捨てなし",
		LangSpanish: "Uso:\n" +
			"`/config` — ver todo\n" +
			"`/config thinking_max_len 200` — actualizar\n" +
			"`/config get thinking_max_len` — ver uno\n\n" +
			"Establecer `0` para no truncar.",
	},
	MsgConfigGetUsage: {
		LangRussian:            "Использование: `/config get thinking_max_len`",
		LangEnglish:            "Usage: `/config get thinking_max_len`",
		LangChinese:            "用法：`/config get thinking_max_len`",
		LangTraditionalChinese: "用法：`/config get thinking_max_len`",
		LangJapanese:           "使い方: `/config get thinking_max_len`",
		LangSpanish:            "Uso: `/config get thinking_max_len`",
	},
	MsgConfigSetUsage: {
		LangRussian:            "Использование: `/config set thinking_max_len 200`",
		LangEnglish:            "Usage: `/config set thinking_max_len 200`",
		LangChinese:            "用法：`/config set thinking_max_len 200`",
		LangTraditionalChinese: "用法：`/config set thinking_max_len 200`",
		LangJapanese:           "使い方: `/config set thinking_max_len 200`",
		LangSpanish:            "Uso: `/config set thinking_max_len 200`",
	},
	MsgConfigUpdated: {
		LangRussian:            "✅ `%s` → `%s`",
		LangEnglish:            "✅ `%s` → `%s`",
		LangChinese:            "✅ `%s` → `%s`",
		LangTraditionalChinese: "✅ `%s` → `%s`",
		LangJapanese:           "✅ `%s` → `%s`",
		LangSpanish:            "✅ `%s` → `%s`",
	},
	MsgConfigKeyNotFound: {
		LangRussian:            "❌ Неизвестный ключ настройки `%s`. Используйте `/config`, чтобы увидеть доступные ключи.",
		LangEnglish:            "❌ Unknown config key `%s`. Use `/config` to see available keys.",
		LangChinese:            "❌ 未知配置项 `%s`。使用 `/config` 查看可用配置。",
		LangTraditionalChinese: "❌ 未知配置項 `%s`。使用 `/config` 查看可用配置。",
		LangJapanese:           "❌ 不明な設定キー `%s`。`/config` で一覧を確認してください。",
		LangSpanish:            "❌ Clave de configuración desconocida `%s`. Use `/config` para ver las disponibles.",
	},
	MsgConfigReloaded: {
		LangRussian:            "✅ Настройки перезагружены\n\nОтображение обновлено: %v\nСинхронизировано провайдеров: %d\nСинхронизировано команд: %d",
		LangEnglish:            "✅ Config reloaded\n\nDisplay updated: %v\nProviders synced: %d\nCommands synced: %d",
		LangChinese:            "✅ 配置已重新加载\n\n显示设置已更新：%v\nProvider 已同步：%d 个\n自定义命令已同步：%d 个",
		LangTraditionalChinese: "✅ 配置已重新載入\n\n顯示設定已更新：%v\nProvider 已同步：%d 個\n自訂命令已同步：%d 個",
		LangJapanese:           "✅ 設定をリロードしました\n\n表示設定更新: %v\nプロバイダ同期: %d 件\nコマンド同期: %d 件",
		LangSpanish:            "✅ Configuración recargada\n\nPantalla actualizada: %v\nProveedores sincronizados: %d\nComandos sincronizados: %d",
	},
	MsgDaemonDoctorGuidance: {
		LangRussian:            "Проверка сравнивает окружение терминала и процесса моста при запуске. Авторизацию и доставку нужно проверить отдельно. Сверьте HOME/PATH и config_file. Если переменных не хватает, проверьте окружение владельца и настройки службы. Для учётных данных проверяется только наличие переменных. Если диспетчер не поддерживается или нет доступа к процессу, результат неизвестен. Выполните daemon status от имени владельца службы. Проверьте изменения перед ручным перезапуском. Команда ничего не меняет.",
		LangEnglish:            "This compares the terminal with the bridge process start environment, not agent authentication or delivery. Review HOME/PATH and config_file differences; for missing variables, check the service owner's environment and service definition. Only variable presence is compared for credentials. Unsupported managers or insufficient process access remain unknown. Run daemon status as the service owner; review changes before manually restarting. Nothing is modified.",
		LangChinese:            "本报告对照终端和桥接进程的启动环境，不验证 agent 认证或投递。请核对 HOME/PATH 和 config_file 差异；变量缺失时检查服务所属用户的环境和服务定义。凭据变量只比较存在性。不支持的服务管理器或进程访问权限不足均报 unknown。请以服务所属用户运行 daemon status，审阅修改后再手动重启。本命令不作修改。",
		LangTraditionalChinese: "本報告對照終端和橋接程序的啟動環境，不驗證 agent 認證或投遞。請核對 HOME/PATH 和 config_file 差異；變數缺失時檢查服務所屬使用者的環境和服務定義。憑證變數只比較存在性。不支援的服務管理器或程序存取權限不足均報 unknown。請以服務所屬使用者執行 daemon status，審閱修改後再手動重新啟動。本命令不作修改。",
		LangJapanese:           "端末とブリッジプロセスの起動環境を比較します。agent の認証や配信は検証しません。HOME/PATH と config_file の差、およびサービス所有者の環境とサービス定義を確認してください。認証変数は存在のみ比較します。非対応の管理方式や権限不足は unknown です。所有者として daemon status を実行し、変更を確認してから手動で再起動してください。変更は行いません。",
		LangSpanish:            "Compara la terminal con el entorno inicial del puente, sin verificar autenticación ni entrega. Revisa diferencias de HOME/PATH y config_file y las variables en el entorno del propietario y la definición del servicio. Para credenciales solo compara presencia. Un gestor no compatible o acceso insuficiente permanece unknown. Ejecuta daemon status como propietario; revisa los cambios antes de reiniciar manualmente. No modifica nada.",
	},
	MsgDoctorEnvironmentObserved: {
		LangRussian:            "Получены данные локального процесса службы и его окружения при запуске. Успешная проверка службы подтверждает только совпадение проверенных параметров. Авторизацию, права и доставку проверьте отдельно.",
		LangEnglish:            "Local service process/start-environment sample collected. A passing daemon stage verifies only these comparisons; authentication, permissions and delivery remain separate checks.",
		LangChinese:            "已采集本机服务进程及启动环境。daemon 环节通过只验证这些比较项；认证、权限和投递仍须分别验证。",
		LangTraditionalChinese: "已收集本機服務程序及啟動環境。daemon 環節通過只驗證這些比較項；認證、權限和投遞仍須分別驗證。",
		LangJapanese:           "ローカルサービスと起動環境を確認しました。daemon の pass はこの比較のみを検証します。認証、権限、配信は別途確認が必要です。",
		LangSpanish:            "Se obtuvo una muestra del servicio local y su entorno inicial. Un pass de daemon solo valida estas comparaciones; autenticación, permisos y entrega se verifican por separado.",
	},
	MsgDoctorEnvironmentMismatch: {
		LangRussian:            "Окружение терминала отличается от окружения службы при запуске. Проверьте daemon_environment. Причина ошибки авторизации или доставки пока неизвестна.",
		LangEnglish:            "Terminal and service startup environment differ. Review daemon_environment checks; this does not establish the cause of an authentication or delivery failure.",
		LangChinese:            "终端与服务启动环境存在差异。请核对 daemon_environment 比较项；这不等于已确定认证或投递失败的原因。",
		LangTraditionalChinese: "終端與服務啟動環境存在差異。請核對 daemon_environment 比較項；這不等於已確定認證或投遞失敗的原因。",
		LangJapanese:           "端末とサービスの起動環境が異なります。daemon_environment を確認してください。認証や配信の失敗原因が確定したわけではありません。",
		LangSpanish:            "El entorno inicial del servicio difiere del terminal. Revisa daemon_environment; esto no establece la causa de un fallo de autenticación o entrega.",
	},
	MsgDoctorAuthUnverified: {
		LangRussian:            "Авторизация не проверена. Проверьте вход через CLI агента с теми же пользователем, HOME и окружением, что у cc-connect.",
		LangEnglish:            "Authentication not verified. Check sign-in using the agent CLI under the same user, HOME and environment as cc-connect.",
		LangChinese:            "认证未验证。请在与 cc-connect 相同的用户、HOME 和环境下，用 agent CLI 检查登录状态。",
		LangTraditionalChinese: "認證未驗證。請在與 cc-connect 相同的使用者、HOME 和環境下，用 agent CLI 檢查登入狀態。",
		LangJapanese:           "認証は未確認です。cc-connect と同じユーザー、HOME、環境で agent CLI のログイン状態を確認してください。",
		LangSpanish:            "Autenticación sin verificar. Comprueba el inicio de sesión con la CLI del agente usando el mismo usuario, HOME y entorno que cc-connect.",
	},
	MsgDoctorPlatformUnverified: {
		LangRussian:            "Соединение и права не проверены. Нет данных о работающем процессе. Проверьте подключение к платформе и права приложения.",
		LangEnglish:            "Connection and permissions not verified: no runtime health evidence is available. Check the platform connection and app permissions.",
		LangChinese:            "连接和权限未验证：平台未提供运行时健康状态。请检查平台连接和应用权限。",
		LangTraditionalChinese: "連線和權限未驗證：平台未提供執行階段健康狀態。請檢查平台連線和應用權限。",
		LangJapanese:           "接続と権限は未確認です。実行時のヘルス情報がありません。プラットフォームの接続とアプリの権限を確認してください。",
		LangSpanish:            "Conexión y permisos sin verificar: no hay información de salud en ejecución. Comprueba la conexión y los permisos de la aplicación.",
	},
	MsgDoctorRunning: {
		LangRussian:            "🏥 Выполняю диагностику...",
		LangEnglish:            "🏥 Running diagnostics...",
		LangChinese:            "🏥 正在运行系统诊断...",
		LangTraditionalChinese: "🏥 正在執行系統診斷...",
		LangJapanese:           "🏥 診断を実行中...",
		LangSpanish:            "🏥 Ejecutando diagnósticos...",
	},
	MsgDoctorTitle: {
		LangRussian:            "🏥 **Отчёт о диагностике системы**\n\n",
		LangEnglish:            "🏥 **System Diagnostic Report**\n\n",
		LangChinese:            "🏥 **系统诊断报告**\n\n",
		LangTraditionalChinese: "🏥 **系統診斷報告**\n\n",
		LangJapanese:           "🏥 **システム診断レポート**\n\n",
		LangSpanish:            "🏥 **Informe de diagnóstico del sistema**\n\n",
	},
	MsgDoctorSummary: {
		LangRussian:            "\n✅ Успешно: %d  ⚠️ Предупреждений: %d  ❌ Ошибок: %d",
		LangEnglish:            "\n✅ %d passed  ⚠️ %d warnings  ❌ %d failed",
		LangChinese:            "\n✅ %d 项通过  ⚠️ %d 项警告  ❌ %d 项失败",
		LangTraditionalChinese: "\n✅ %d 項通過  ⚠️ %d 項警告  ❌ %d 項失敗",
		LangJapanese:           "\n✅ %d 合格  ⚠️ %d 警告  ❌ %d 失敗",
		LangSpanish:            "\n✅ %d aprobados  ⚠️ %d advertencias  ❌ %d fallidos",
	},
	MsgRestarting: {
		LangRussian:            "🔄 Перезапускаю cc-connect...",
		LangEnglish:            "🔄 Restarting cc-connect...",
		LangChinese:            "🔄 正在重启 cc-connect...",
		LangTraditionalChinese: "🔄 正在重啟 cc-connect...",
		LangJapanese:           "🔄 cc-connect を再起動中...",
		LangSpanish:            "🔄 Reiniciando cc-connect...",
	},
	MsgRestartSuccess: {
		LangRussian:            "✅ cc-connect успешно перезапущен.",
		LangEnglish:            "✅ cc-connect restarted successfully.",
		LangChinese:            "✅ cc-connect 重启成功。",
		LangTraditionalChinese: "✅ cc-connect 重啟成功。",
		LangJapanese:           "✅ cc-connect の再起動が完了しました。",
		LangSpanish:            "✅ cc-connect se reinició correctamente.",
	},
	MsgUpgradeChecking: {
		LangRussian:            "🔍 Проверяю обновления...",
		LangEnglish:            "🔍 Checking for updates...",
		LangChinese:            "🔍 正在检查更新...",
		LangTraditionalChinese: "🔍 正在檢查更新...",
		LangJapanese:           "🔍 アップデートを確認中...",
		LangSpanish:            "🔍 Buscando actualizaciones...",
	},
	MsgUpgradeUpToDate: {
		LangRussian:            "✅ Уже установлена актуальная версия (%s)",
		LangEnglish:            "✅ Already up to date (%s)",
		LangChinese:            "✅ 已是最新版本 (%s)",
		LangTraditionalChinese: "✅ 已是最新版本 (%s)",
		LangJapanese:           "✅ 最新バージョンです (%s)",
		LangSpanish:            "✅ Ya está actualizado (%s)",
	},
	MsgUpgradeAvailable: {
		LangRussian: "🆕 Доступна новая версия!\n\n\nТекущая: **%s**\nНовая:   **%s**\n\n\n%s\n\n\nДля установки выполните `/upgrade confirm`.",
		LangEnglish: "🆕 New version available!\n\n\n" +
			"Current: **%s**\n" +
			"Latest:  **%s**\n\n\n" +
			"%s\n\n\n" +
			"Run `/upgrade confirm` to install.",
		LangChinese: "🆕 发现新版本！\n\n\n" +
			"当前版本：**%s**\n" +
			"最新版本：**%s**\n\n\n" +
			"%s\n\n\n" +
			"执行 `/upgrade confirm` 进行更新。",
		LangTraditionalChinese: "🆕 發現新版本！\n\n\n" +
			"當前版本：**%s**\n" +
			"最新版本：**%s**\n\n\n" +
			"%s\n\n\n" +
			"執行 `/upgrade confirm` 進行更新。",
		LangJapanese: "🆕 新しいバージョンがあります！\n\n\n" +
			"現在: **%s**\n" +
			"最新: **%s**\n\n\n" +
			"%s\n\n" +
			"`/upgrade confirm` でインストール。",
		LangSpanish: "🆕 ¡Nueva versión disponible!\n\n\n" +
			"Actual: **%s**\n" +
			"Última: **%s**\n\n\n" +
			"%s\n\n\n" +
			"Ejecute `/upgrade confirm` para instalar.",
	},
	MsgUpgradeDownloading: {
		LangRussian:            "⬇️ Загружаю %s ...",
		LangEnglish:            "⬇️ Downloading %s ...",
		LangChinese:            "⬇️ 正在下载 %s ...",
		LangTraditionalChinese: "⬇️ 正在下載 %s ...",
		LangJapanese:           "⬇️ ダウンロード中 %s ...",
		LangSpanish:            "⬇️ Descargando %s ...",
	},
	MsgUpgradeSuccess: {
		LangRussian:            "✅ Обновление до **%s** выполнено! Перезапускаю...",
		LangEnglish:            "✅ Updated to **%s** successfully! Restarting...",
		LangChinese:            "✅ 已成功更新到 **%s**！正在重启...",
		LangTraditionalChinese: "✅ 已成功更新到 **%s**！正在重啟...",
		LangJapanese:           "✅ **%s** に更新しました！再起動中...",
		LangSpanish:            "✅ ¡Actualizado a **%s** con éxito! Reiniciando...",
	},
	MsgUpgradeDevBuild: {
		LangRussian:            "⚠️ Используется сборка для разработки — проверка версии недоступна. Соберите из исходников или установите релизную версию.",
		LangEnglish:            "⚠️ Running a dev build — version check is not available. Please build from source or install a release version.",
		LangChinese:            "⚠️ 当前为开发版本，无法检查更新。请从源码构建或安装正式发布版本。",
		LangTraditionalChinese: "⚠️ 當前為開發版本，無法檢查更新。請從源碼構建或安裝正式發佈版本。",
		LangJapanese:           "⚠️ 開発ビルドのため、バージョン確認ができません。ソースからビルドするか、リリース版をインストールしてください。",
		LangSpanish:            "⚠️ Compilación de desarrollo — la verificación de versión no está disponible. Compile desde el código fuente o instale una versión publicada.",
	},
	MsgWebNotSupported: {
		LangRussian:            "⚠️ Веб-панель недоступна в этой сборке. Для её включения пересоберите без тега `no_web`.",
		LangEnglish:            "⚠️ Web admin is not available in this build. Rebuild without the `no_web` tag to enable it.",
		LangChinese:            "⚠️ 当前版本未包含 Web 管理后台。请去掉 `no_web` 标签重新编译以启用。",
		LangTraditionalChinese: "⚠️ 目前版本未包含 Web 管理後台。請移除 `no_web` 標籤重新編譯以啟用。",
		LangJapanese:           "⚠️ このビルドにはWeb管理画面が含まれていません。`no_web` タグなしで再ビルドしてください。",
		LangSpanish:            "⚠️ La administración web no está incluida en esta compilación. Recompile sin la etiqueta `no_web`.",
	},
	MsgWebNotEnabled: {
		LangRussian:            "ℹ️ Веб-панель не включена.\n\nИспользуйте `/web setup`, чтобы настроить и включить её.",
		LangEnglish:            "ℹ️ Web admin is not enabled.\n\nUse `/web setup` to configure and enable it.",
		LangChinese:            "ℹ️ Web 管理后台未启用。\n\n使用 `/web setup` 配置并启用。",
		LangTraditionalChinese: "ℹ️ Web 管理後台未啟用。\n\n使用 `/web setup` 設定並啟用。",
		LangJapanese:           "ℹ️ Web管理画面は有効になっていません。\n\n`/web setup` で設定して有効にしてください。",
		LangSpanish:            "ℹ️ La administración web no está habilitada.\n\nUsa `/web setup` para configurarla.",
	},
	MsgWebSetupSuccess: {
		LangRussian: "✅ Веб-панель настроена!\n\n🌐 URL: %s\n🔑 Токен: `%s`\n\nОткройте URL в браузере и войдите с помощью токена.",
		LangEnglish: "✅ Web admin configured!\n\n" +
			"🌐 URL: %s\n🔑 Token: `%s`\n\n" +
			"Open the URL in your browser and use the token to log in.",
		LangChinese: "✅ Web 管理后台配置完成！\n\n" +
			"🌐 地址：%s\n🔑 令牌：`%s`\n\n" +
			"在浏览器打开地址，使用令牌登录。",
		LangTraditionalChinese: "✅ Web 管理後台設定完成！\n\n" +
			"🌐 網址：%s\n🔑 權杖：`%s`\n\n" +
			"在瀏覽器開啟網址，使用權杖登入。",
		LangJapanese: "✅ Web管理画面の設定が完了しました！\n\n" +
			"🌐 URL: %s\n🔑 トークン: `%s`\n\n" +
			"ブラウザでURLを開き、トークンでログインしてください。",
		LangSpanish: "✅ Administración web configurada!\n\n" +
			"🌐 URL: %s\n🔑 Token: `%s`\n\n" +
			"Abre la URL en tu navegador y usa el token para iniciar sesión.",
	},
	MsgWebNeedRestart: {
		LangRussian:            "🔄 Перезапустите службу командой `/restart`, чтобы активировать веб-панель.",
		LangEnglish:            "🔄 Restart the service with `/restart` to activate the web admin.",
		LangChinese:            "🔄 请使用 `/restart` 重启服务以激活 Web 管理后台。",
		LangTraditionalChinese: "🔄 請使用 `/restart` 重新啟動服務以啟動 Web 管理後台。",
		LangJapanese:           "🔄 `/restart` でサービスを再起動して、Web管理画面を有効にしてください。",
		LangSpanish:            "🔄 Reinicia el servicio con `/restart` para activar la administración web.",
	},
	MsgWebStatus: {
		LangRussian:            "🌐 **Веб-панель**\n\nURL: %s",
		LangEnglish:            "🌐 **Web Admin**\n\nURL: %s",
		LangChinese:            "🌐 **Web 管理后台**\n\n地址：%s",
		LangTraditionalChinese: "🌐 **Web 管理後台**\n\n網址：%s",
		LangJapanese:           "🌐 **Web管理画面**\n\nURL: %s",
		LangSpanish:            "🌐 **Administración Web**\n\nURL: %s",
	},
	MsgAliasEmpty: {
		LangRussian:            "Псевдонимы не настроены. Создайте их через `/alias add <trigger> <command>`.",
		LangEnglish:            "No aliases configured. Use `/alias add <trigger> <command>` to create one.",
		LangChinese:            "暂无别名配置。使用 `/alias add <触发词> <命令>` 创建别名。",
		LangTraditionalChinese: "尚無別名配置。使用 `/alias add <觸發詞> <命令>` 建立別名。",
		LangJapanese:           "エイリアスは設定されていません。`/alias add <トリガー> <コマンド>` で作成してください。",
		LangSpanish:            "No hay alias configurados. Use `/alias add <trigger> <comando>` para crear uno.",
	},
	MsgAliasListHeader: {
		LangRussian:            "📎 Псевдонимы (%d)",
		LangEnglish:            "📎 Aliases (%d)",
		LangChinese:            "📎 命令别名 (%d)",
		LangTraditionalChinese: "📎 命令別名 (%d)",
		LangJapanese:           "📎 エイリアス (%d)",
		LangSpanish:            "📎 Alias (%d)",
	},
	MsgAliasAdded: {
		LangRussian:            "✅ Псевдоним добавлен: %s → %s",
		LangEnglish:            "✅ Alias added: %s → %s",
		LangChinese:            "✅ 别名已添加：%s → %s",
		LangTraditionalChinese: "✅ 別名已新增：%s → %s",
		LangJapanese:           "✅ エイリアス追加：%s → %s",
		LangSpanish:            "✅ Alias añadido: %s → %s",
	},
	MsgAliasDeleted: {
		LangRussian:            "✅ Псевдоним удалён: %s",
		LangEnglish:            "✅ Alias removed: %s",
		LangChinese:            "✅ 别名已删除：%s",
		LangTraditionalChinese: "✅ 別名已刪除：%s",
		LangJapanese:           "✅ エイリアス削除：%s",
		LangSpanish:            "✅ Alias eliminado: %s",
	},
	MsgAliasNotFound: {
		LangRussian:            "❌ Псевдоним `%s` не найден.",
		LangEnglish:            "❌ Alias `%s` not found.",
		LangChinese:            "❌ 别名 `%s` 不存在。",
		LangTraditionalChinese: "❌ 別名 `%s` 不存在。",
		LangJapanese:           "❌ エイリアス `%s` が見つかりません。",
		LangSpanish:            "❌ Alias `%s` no encontrado.",
	},
	MsgAliasUsage: {
		LangRussian:            "Использование:\n  `/alias` — список псевдонимов\n  `/alias add <trigger> <command>` — добавить псевдоним\n  `/alias del <trigger>` — удалить псевдоним\n\nПример: `/alias add помощь /help`",
		LangEnglish:            "Usage:\n  `/alias` — list all aliases\n  `/alias add <trigger> <command>` — add alias\n  `/alias del <trigger>` — remove alias\n\nExample: `/alias add 帮助 /help`",
		LangChinese:            "用法：\n  `/alias` — 列出所有别名\n  `/alias add <触发词> <命令>` — 添加别名\n  `/alias del <触发词>` — 删除别名\n\n示例：`/alias add 帮助 /help`",
		LangTraditionalChinese: "用法：\n  `/alias` — 列出所有別名\n  `/alias add <觸發詞> <命令>` — 新增別名\n  `/alias del <觸發詞>` — 刪除別名\n\n範例：`/alias add 幫助 /help`",
		LangJapanese:           "使い方：\n  `/alias` — エイリアス一覧\n  `/alias add <トリガー> <コマンド>` — 追加\n  `/alias del <トリガー>` — 削除\n\n例: `/alias add ヘルプ /help`",
		LangSpanish:            "Uso:\n  `/alias` — listar aliases\n  `/alias add <trigger> <comando>` — añadir alias\n  `/alias del <trigger>` — eliminar alias\n\nEjemplo: `/alias add ayuda /help`",
	},
	MsgNewSessionCreated: {
		LangRussian:            "✅ Новая сессия создана",
		LangEnglish:            "✅ New session created",
		LangChinese:            "✅ 新会话已创建",
		LangTraditionalChinese: "✅ 新會話已建立",
		LangJapanese:           "✅ 新しいセッションを作成しました",
		LangSpanish:            "✅ Nueva sesión creada",
	},
	MsgNewSessionCreatedName: {
		LangRussian:            "✅ Создана новая сессия: **%s**",
		LangEnglish:            "✅ New session created: **%s**",
		LangChinese:            "✅ 新会话已创建：**%s**",
		LangTraditionalChinese: "✅ 新會話已建立：**%s**",
		LangJapanese:           "✅ 新しいセッションを作成しました：**%s**",
		LangSpanish:            "✅ Nueva sesión creada: **%s**",
	},
	MsgPreviousTaskStopped: {
		LangRussian:            "При сбросе сессии предыдущая задача остановлена.",
		LangEnglish:            "Previous task stopped during session reset.",
		LangChinese:            "重置会话时已停止上一项任务。",
		LangTraditionalChinese: "重設對話時已停止上一項任務。",
		LangJapanese:           "セッションのリセット時に前のタスクを停止しました。",
		LangSpanish:            "La tarea anterior se detuvo al reiniciar la sesión.",
	},
	MsgPreviousTaskUnconfirmed: {
		LangRussian:            "Не удалось подтвердить остановку процесса предыдущей задачи. См. отдельное предупреждение о закрытии.",
		LangEnglish:            "The previous task's process could not be confirmed stopped; check the separate close warning.",
		LangChinese:            "无法确认上一项任务的进程已停止；请查看单独的关闭警告。",
		LangTraditionalChinese: "無法確認上一項任務的程序已停止；請查看另行顯示的關閉警告。",
		LangJapanese:           "前のタスクのプロセスが停止したことを確認できません。別途表示された終了警告を確認してください。",
		LangSpanish:            "No se pudo confirmar que el proceso anterior se detuviera; revisa el aviso de cierre por separado.",
	},
	MsgQueuedMessagesDropped: {
		LangRussian:            "При сбросе сессии удалено сообщений из очереди: %d.",
		LangEnglish:            "%d queued message(s) dropped during session reset.",
		LangChinese:            "重置会话时丢弃了 %d 条排队消息。",
		LangTraditionalChinese: "重設對話時捨棄了 %d 則佇列訊息。",
		LangJapanese:           "セッションのリセット時にキュー内のメッセージ %d 件を破棄しました。",
		LangSpanish:            "Se descartaron %d mensajes en cola al reiniciar la sesión.",
	},
	MsgMessageDiscardedBySessionReset: {
		LangRussian:            "Сообщение удалено при сбросе сессии. Отправьте его ещё раз в новой сессии.",
		LangEnglish:            "This message was discarded because the session was reset. Please send it again in the new session.",
		LangChinese:            "会话已重置，这条消息未执行。请在新会话中重新发送。",
		LangTraditionalChinese: "對話已重設，這則訊息未執行。請在新對話中重新傳送。",
		LangJapanese:           "セッションがリセットされたため、このメッセージは実行されませんでした。新しいセッションでもう一度送信してください。",
		LangSpanish:            "Este mensaje se descartó porque se reinició la sesión. Envíalo de nuevo en la sesión nueva.",
	},
	MsgSessionAutoResetIdle: {
		LangRussian:            "⏰ Сессия автоматически сброшена после %d мин бездействия.",
		LangEnglish:            "⏰ Session auto-reset after %d minute(s) of inactivity.",
		LangChinese:            "⏰ 因空闲超过 %d 分钟，已自动切换到新会话。",
		LangTraditionalChinese: "⏰ 因閒置超過 %d 分鐘，已自動切換到新會話。",
		LangJapanese:           "⏰ %d 分以上操作がなかったため、新しいセッションに自動切り替えました。",
		LangSpanish:            "⏰ La sesión se reinició automáticamente tras %d minuto(s) de inactividad.",
	},
	MsgSessionClosingGraceful: {
		LangRussian:            "⏳ Завершаю предыдущую сессию (обычно несколько секунд, максимум 2 минуты). Новая сессия запустится автоматически.",
		LangEnglish:            "⏳ Wrapping up your previous session (usually a few seconds, up to 2 minutes). Your new session will start automatically.",
		LangChinese:            "⏳ 正在结束上一个会话（通常几秒钟，最多2分钟）。新会话将自动启动。",
		LangTraditionalChinese: "⏳ 正在結束上一個會話（通常幾秒鐘，最多2分鐘）。新會話將自動啟動。",
		LangJapanese:           "⏳ 前のセッションを終了中です（通常は数秒、最大2分）。新しいセッションは自動的に開始されます。",
		LangSpanish:            "⏳ Cerrando la sesión anterior (normalmente unos segundos, hasta 2 minutos). La nueva sesión se iniciará automáticamente.",
	},
	MsgDeleteUsage: {
		LangRussian:            "Использование: `/delete <number>`, `/delete 1,2,3`, `/delete 3-7` или `/delete 1,3-5,8`.\nНомера сессий можно посмотреть через `/list`.",
		LangEnglish:            "Usage: `/delete <number>` or `/delete 1,2,3` or `/delete 3-7` or `/delete 1,3-5,8`.\nUse `/list` to see session numbers.",
		LangChinese:            "用法：`/delete <序号>`，或 `/delete 1,2,3`，或 `/delete 3-7`，或 `/delete 1,3-5,8`。\n使用 `/list` 查看会话序号。",
		LangTraditionalChinese: "用法：`/delete <序號>`，或 `/delete 1,2,3`，或 `/delete 3-7`，或 `/delete 1,3-5,8`。\n使用 `/list` 查看會話序號。",
		LangJapanese:           "使い方：`/delete <番号>`、または `/delete 1,2,3`、または `/delete 3-7`、または `/delete 1,3-5,8`。\n`/list` で番号を確認できます。",
		LangSpanish:            "Uso: `/delete <número>` o `/delete 1,2,3` o `/delete 3-7` o `/delete 1,3-5,8`.\nUse `/list` para ver los números.",
	},
	MsgDeleteSuccess: {
		LangRussian:            "🗑️ Сессия удалена: %s",
		LangEnglish:            "🗑️ Session deleted: %s",
		LangChinese:            "🗑️ 会话已删除：%s",
		LangTraditionalChinese: "🗑️ 會話已刪除：%s",
		LangJapanese:           "🗑️ セッション削除：%s",
		LangSpanish:            "🗑️ Sesión eliminada: %s",
	},
	MsgSwitchSuccess: {
		LangRussian:            "✅ Выбрана сессия: %s (%s, сообщений: %d)",
		LangEnglish:            "✅ Switched to: %s (%s, %d msgs)",
		LangChinese:            "✅ 已切换到：%s（%s，%d 条消息）",
		LangTraditionalChinese: "✅ 已切換到：%s（%s，%d 則訊息）",
		LangJapanese:           "✅ 切り替え：%s（%s、%d件）",
		LangSpanish:            "✅ Cambiado a: %s (%s, %d mensajes)",
	},
	MsgSwitchNoMatch: {
		LangRussian:            "❌ Нет сессий, соответствующих %q",
		LangEnglish:            "❌ No session matching %q",
		LangChinese:            "❌ 没有找到匹配 %q 的会话",
		LangTraditionalChinese: "❌ 沒有找到匹配 %q 的會話",
		LangJapanese:           "❌ %q に一致するセッションが見つかりません",
		LangSpanish:            "❌ No hay sesión que coincida con %q",
	},
	MsgSwitchNoSession: {
		LangRussian:            "❌ Нет сессии №%d",
		LangEnglish:            "❌ No session #%d",
		LangChinese:            "❌ 没有第 %d 个会话",
		LangTraditionalChinese: "❌ 沒有第 %d 個會話",
		LangJapanese:           "❌ セッション #%d が見つかりません",
		LangSpanish:            "❌ No hay sesión #%d",
	},
	MsgCommandTimeout: {
		LangRussian:            "⏰ Время выполнения команды истекло (60 с): `%s`",
		LangEnglish:            "⏰ Command timed out (60s): `%s`",
		LangChinese:            "⏰ 命令超时 (60秒): `%s`",
		LangTraditionalChinese: "⏰ 命令逾時 (60秒): `%s`",
		LangJapanese:           "⏰ コマンドがタイムアウトしました (60秒): `%s`",
		LangSpanish:            "⏰ Comando agotado (60s): `%s`",
	},
	MsgDeleteActiveDenied: {
		LangRussian:            "❌ Нельзя удалить активную сессию. Сначала переключитесь на другую.",
		LangEnglish:            "❌ Cannot delete the currently active session. Switch to another session first.",
		LangChinese:            "❌ 不能删除当前活跃会话，请先切换到其他会话。",
		LangTraditionalChinese: "❌ 不能刪除當前活躍會話，請先切換到其他會話。",
		LangJapanese:           "❌ 現在アクティブなセッションは削除できません。先に別のセッションに切り替えてください。",
		LangSpanish:            "❌ No se puede eliminar la sesión activa. Cambie a otra sesión primero.",
	},
	MsgDeleteNotSupported: {
		LangRussian:            "❌ Этот агент не поддерживает удаление сессий.",
		LangEnglish:            "❌ This agent does not support session deletion.",
		LangChinese:            "❌ 当前 Agent 不支持删除会话。",
		LangTraditionalChinese: "❌ 當前 Agent 不支持刪除會話。",
		LangJapanese:           "❌ このエージェントはセッション削除をサポートしていません。",
		LangSpanish:            "❌ Este agente no admite la eliminación de sesiones.",
	},
	MsgDeleteModeTitle: {
		LangRussian:            "Удаление сессий",
		LangEnglish:            "Delete Sessions",
		LangChinese:            "删除会话",
		LangTraditionalChinese: "刪除會話",
		LangJapanese:           "セッション削除",
		LangSpanish:            "Eliminar sesiones",
	},
	MsgDeleteModeSelect: {
		LangRussian:            "Выбрать",
		LangEnglish:            "Select",
		LangChinese:            "选择",
		LangTraditionalChinese: "選擇",
		LangJapanese:           "選択",
		LangSpanish:            "Seleccionar",
	},
	MsgDeleteModeSelected: {
		LangRussian:            "Выбрано",
		LangEnglish:            "Selected",
		LangChinese:            "已选",
		LangTraditionalChinese: "已選",
		LangJapanese:           "選択済み",
		LangSpanish:            "Seleccionado",
	},
	MsgDeleteModeSelectedCount: {
		LangRussian:            "Выбрано: %d",
		LangEnglish:            "%d selected",
		LangChinese:            "已选 %d 项",
		LangTraditionalChinese: "已選 %d 項",
		LangJapanese:           "%d 件を選択中",
		LangSpanish:            "%d seleccionadas",
	},
	MsgDeleteModeDeleteSelected: {
		LangRussian:            "Удалить выбранные",
		LangEnglish:            "Delete Selected",
		LangChinese:            "删除已选",
		LangTraditionalChinese: "刪除已選",
		LangJapanese:           "選択項目を削除",
		LangSpanish:            "Eliminar seleccionadas",
	},
	MsgDeleteModeCancel: {
		LangRussian:            "Отмена",
		LangEnglish:            "Cancel",
		LangChinese:            "取消",
		LangTraditionalChinese: "取消",
		LangJapanese:           "キャンセル",
		LangSpanish:            "Cancelar",
	},
	MsgDeleteModeConfirmTitle: {
		LangRussian:            "Подтверждение удаления",
		LangEnglish:            "Confirm Delete",
		LangChinese:            "确认删除",
		LangTraditionalChinese: "確認刪除",
		LangJapanese:           "削除確認",
		LangSpanish:            "Confirmar eliminación",
	},
	MsgDeleteModeConfirmButton: {
		LangRussian:            "Подтвердить удаление",
		LangEnglish:            "Confirm Delete",
		LangChinese:            "确认删除",
		LangTraditionalChinese: "確認刪除",
		LangJapanese:           "削除を確認",
		LangSpanish:            "Confirmar eliminación",
	},
	MsgDeleteModeBackButton: {
		LangRussian:            "Назад",
		LangEnglish:            "Back",
		LangChinese:            "返回继续选择",
		LangTraditionalChinese: "返回繼續選擇",
		LangJapanese:           "選択に戻る",
		LangSpanish:            "Volver",
	},
	MsgDeleteModeEmptySelection: {
		LangRussian:            "Выберите хотя бы одну сессию.",
		LangEnglish:            "Select at least one session.",
		LangChinese:            "请至少选择一个会话。",
		LangTraditionalChinese: "請至少選擇一個會話。",
		LangJapanese:           "少なくとも 1 つのセッションを選択してください。",
		LangSpanish:            "Seleccione al menos una sesión.",
	},
	MsgDeleteModeResultTitle: {
		LangRussian:            "Результат удаления",
		LangEnglish:            "Delete Result",
		LangChinese:            "删除结果",
		LangTraditionalChinese: "刪除結果",
		LangJapanese:           "削除結果",
		LangSpanish:            "Resultado de eliminación",
	},
	MsgDeleteModeDeletingTitle: {
		LangRussian:            "Удаляю сессии...",
		LangEnglish:            "Deleting Sessions...",
		LangChinese:            "正在删除会话...",
		LangTraditionalChinese: "正在刪除會話...",
		LangJapanese:           "セッションを削除中...",
		LangSpanish:            "Eliminando sesiones...",
	},
	MsgDeleteModeDeletingBody: {
		LangRussian:            "Удаляю сессии (%d), подождите...",
		LangEnglish:            "Deleting %d session(s), please wait...",
		LangChinese:            "正在删除 %d 个会话，请稍候...",
		LangTraditionalChinese: "正在刪除 %d 個會話，請稍候...",
		LangJapanese:           "%d 件のセッションを削除中、お待ちください...",
		LangSpanish:            "Eliminando %d sesión(es), por favor espere...",
	},
	MsgDeleteModeMissingSession: {
		LangRussian:            "❌ Выбранная сессия не найдена: %s",
		LangEnglish:            "❌ Missing selected session: %s",
		LangChinese:            "❌ 已选会话不存在：%s",
		LangTraditionalChinese: "❌ 已選會話不存在：%s",
		LangJapanese:           "❌ 選択したセッションが見つかりません: %s",
		LangSpanish:            "❌ Falta la sesión seleccionada: %s",
	},
	MsgBannedWordBlocked: {
		LangRussian:            "⚠️ Сообщение заблокировано: оно содержит запрещённое слово.",
		LangEnglish:            "⚠️ Your message was blocked because it contains a prohibited word.",
		LangChinese:            "⚠️ 消息已被拦截，包含违禁词。",
		LangTraditionalChinese: "⚠️ 訊息已被攔截，包含違禁詞。",
		LangJapanese:           "⚠️ 禁止ワードが含まれているため、メッセージがブロックされました。",
		LangSpanish:            "⚠️ Su mensaje fue bloqueado porque contiene una palabra prohibida.",
	},
	MsgCommandDisabled: {
		LangRussian:            "🚫 Команда `%s` отключена для этого проекта.",
		LangEnglish:            "🚫 Command `%s` is disabled for this project.",
		LangChinese:            "🚫 命令 `%s` 在当前项目中已被禁用。",
		LangTraditionalChinese: "🚫 命令 `%s` 在當前專案中已被停用。",
		LangJapanese:           "🚫 コマンド `%s` はこのプロジェクトで無効化されています。",
		LangSpanish:            "🚫 El comando `%s` está deshabilitado para este proyecto.",
	},
	MsgCardActorRequired: {
		LangRussian:            "🔒 Не удалось определить, кто нажал на карточку. Используйте текстовую команду.",
		LangEnglish:            "🔒 Cannot verify who clicked this card. Please use the text command instead.",
		LangChinese:            "🔒 无法确认此卡片的点击者身份，请改用文本命令。",
		LangTraditionalChinese: "🔒 無法確認此卡片的點擊者身分，請改用文字命令。",
		LangJapanese:           "🔒 このカードをクリックしたユーザーを確認できません。テキストコマンドを使用してください。",
		LangSpanish:            "🔒 No se puede verificar quién pulsó esta tarjeta. Usa el comando de texto.",
	},
	MsgAdminRequired: {
		LangRussian:            "🔒 Для команды `%s` нужны права администратора. Укажите пользователей в `admin_from` в настройках, чтобы предоставить доступ.",
		LangEnglish:            "🔒 Command `%s` requires admin privilege. Set `admin_from` in config to authorize users.",
		LangChinese:            "🔒 命令 `%s` 需要管理员权限。请在配置中设置 `admin_from` 来授权用户。",
		LangTraditionalChinese: "🔒 命令 `%s` 需要管理員權限。請在配置中設定 `admin_from` 來授權使用者。",
		LangJapanese:           "🔒 コマンド `%s` には管理者権限が必要です。設定で `admin_from` を設定してユーザーを承認してください。",
		LangSpanish:            "🔒 El comando `%s` requiere privilegios de administrador. Configure `admin_from` en la configuración.",
	},
	MsgRateLimited: {
		LangRussian:            "⏳ Вы отправляете сообщения слишком быстро. Немного подождите.",
		LangEnglish:            "⏳ You are sending messages too fast. Please wait a moment.",
		LangChinese:            "⏳ 消息发送过快，请稍后再试。",
		LangTraditionalChinese: "⏳ 訊息發送過快，請稍後再試。",
		LangJapanese:           "⏳ メッセージの送信が速すぎます。しばらくお待ちください。",
		LangSpanish:            "⏳ Estás enviando mensajes demasiado rápido. Espera un momento.",
	},
	MsgPsSent: {
		LangRussian:            "✅ Дополнение доставлено.",
		LangEnglish:            "✅ P.S. delivered.",
		LangChinese:            "✅ P.S. 已送达。",
		LangTraditionalChinese: "✅ P.S. 已送達。",
		LangJapanese:           "✅ P.S. を送信しました。",
		LangSpanish:            "✅ P.S. entregado.",
	},
	MsgPsSendFailed: {
		LangRussian:            "❌ Не удалось доставить дополнение.",
		LangEnglish:            "❌ Failed to deliver P.S.",
		LangChinese:            "❌ P.S. 发送失败。",
		LangTraditionalChinese: "❌ P.S. 傳送失敗。",
		LangJapanese:           "❌ P.S. の送信に失敗しました。",
		LangSpanish:            "❌ Error al entregar el P.S.",
	},
	MsgPsQueued: {
		LangRussian:            "📬 Агент не принимает дополнения во время работы. Ваше дополнение поставлено в очередь и будет обработано после завершения текущей задачи.",
		LangEnglish:            "📬 This agent cannot take a P.S. in the middle of a task, so it is queued and will be handled after the current task finishes.",
		LangChinese:            "📬 当前 agent 不支持在任务进行中补充，P.S. 已排队，将在当前任务完成后处理。",
		LangTraditionalChinese: "📬 目前的 agent 不支援在任務進行中補充，P.S. 已排隊，將在目前任務完成後處理。",
		LangJapanese:           "📬 このエージェントはタスク実行中の P.S. に対応していないため、キューに入れました。現在のタスク完了後に処理します。",
		LangSpanish:            "📬 Este agente no admite un P.S. durante una tarea; quedó en cola y se procesará cuando termine la tarea actual.",
	},
	MsgGoalUsage: {
		LangEnglish:            "Usage: /goal [set <objective> [--budget N] | edit <objective> | show | pause | resume | clear | budget <N|none>] (objective: 1–4000 characters; budget: positive tokens).",
		LangChinese:            "用法：/goal [set <目标> [--budget N] | edit <目标> | show | pause | resume | clear | budget <N|none>]（目标 1–4000 字；预算为正整数 token）。",
		LangTraditionalChinese: "用法：/goal [set <目標> [--budget N] | edit <目標> | show | pause | resume | clear | budget <N|none>]（目標 1–4000 字；預算為正整數 token）。",
		LangJapanese:           "使い方: /goal [set <目標> [--budget N] | edit <目標> | show | pause | resume | clear | budget <N|none>]（目標 1–4000 文字、予算は正のトークン数）。",
		LangSpanish:            "Uso: /goal [set <objetivo> [--budget N] | edit <objetivo> | show | pause | resume | clear | budget <N|none>] (1–4000 caracteres; presupuesto positivo).",
	},
	MsgGoalUnsupported: {
		LangEnglish:            "Native goals are unavailable on this agent backend. Use a compatible agent with backend = \"app_server\".",
		LangChinese:            "当前 agent 后端不支持原生 Goal。请使用兼容的 agent 并配置 backend = \"app_server\"。",
		LangTraditionalChinese: "目前 agent 後端不支援原生 Goal。請使用相容的 agent 並設定 backend = \"app_server\"。",
		LangJapanese:           "このバックエンドはネイティブ Goal に対応していません。対応エージェントで backend = \"app_server\" を設定してください。",
		LangSpanish:            "Este backend no admite objetivos nativos. Utiliza un agente compatible con backend = \"app_server\".",
	},
	MsgGoalError: {
		LangEnglish:            "Goal operation failed: %v",
		LangChinese:            "Goal 操作失败：%v",
		LangTraditionalChinese: "Goal 操作失敗：%v",
		LangJapanese:           "Goal 操作に失敗しました: %v",
		LangSpanish:            "Error al gestionar el objetivo: %v",
	},
	MsgGoalCleared: {
		LangEnglish:            "Goal cleared.",
		LangChinese:            "Goal 已清除。",
		LangTraditionalChinese: "Goal 已清除。",
		LangJapanese:           "Goal を削除しました。",
		LangSpanish:            "Objetivo eliminado.",
	},
	MsgGoalNone: {
		LangEnglish:            "No Goal is set. Use /goal set <objective> [--budget N].",
		LangChinese:            "当前没有 Goal。使用 /goal set <目标> [--budget N] 设置。",
		LangTraditionalChinese: "目前沒有 Goal。使用 /goal set <目標> [--budget N] 設定。",
		LangJapanese:           "Goal はありません。/goal set <目標> [--budget N] で設定できます。",
		LangSpanish:            "No hay objetivo. Usa /goal set <objetivo> [--budget N].",
	},
	MsgGoalUnlimited: {
		LangEnglish:            "unlimited",
		LangChinese:            "不限",
		LangTraditionalChinese: "不限",
		LangJapanese:           "無制限",
		LangSpanish:            "sin límite",
	},
	MsgGoalStatus: {
		LangEnglish:            "Goal: %s\n%s\nTokens: %d / %s · Elapsed: %d s",
		LangChinese:            "Goal：%s\n%s\nToken：%d / %s · 已用时：%d 秒",
		LangTraditionalChinese: "Goal：%s\n%s\nToken：%d / %s · 已用時：%d 秒",
		LangJapanese:           "Goal: %s\n%s\nトークン: %d / %s · 経過: %d 秒",
		LangSpanish:            "Objetivo: %s\n%s\nTokens: %d / %s · Tiempo: %d s",
	},
	MsgSteerRunInterrupted: {
		LangEnglish:            "⚠️ The accepted input's agent process exited before its reply finished. The input will not be resent.",
		LangChinese:            "⚠️ Agent 已接收输入，但在回复完成前退出；该输入不会自动重发。",
		LangTraditionalChinese: "⚠️ Agent 已接收輸入，但在回覆完成前退出；該輸入不會自動重送。",
		LangJapanese:           "⚠️ 入力は受理されましたが、応答完了前にエージェントが終了しました。自動再送はしません。",
		LangSpanish:            "⚠️ El agente aceptó la entrada, pero salió antes de completar la respuesta. No se reenviará.",
	},
	MsgSteerDeliveryUnknown: {
		LangEnglish:            "⚠️ Input delivery could not be confirmed. It will not be resent automatically. Use /stop or /new before sending more input; the current task may still finish.",
		LangChinese:            "⚠️ 无法确认输入是否送达，不会自动重发。请先 /stop 或 /new 再发送后续消息；当前任务仍可能完成。",
		LangTraditionalChinese: "⚠️ 無法確認輸入是否送達，不會自動重送。請先 /stop 或 /new 再傳送後續訊息；目前任務仍可能完成。",
		LangJapanese:           "⚠️ 入力の配信を確認できず、自動再送はしません。追加の入力前に /stop または /new を実行してください。現在のタスクは完了する場合があります。",
		LangSpanish:            "⚠️ No se pudo confirmar la entrega y no se reenviará automáticamente. Usa /stop o /new antes de enviar más; la tarea actual puede terminar.",
	},
	MsgSteerInputPaused: {
		LangEnglish:            "⚠️ Earlier input has unconfirmed delivery. Use /stop or /new before sending more input; the current task may still finish.",
		LangChinese:            "⚠️ 之前输入的送达状态未知。请先 /stop 或 /new，再发送后续消息；当前任务仍可能完成。",
		LangTraditionalChinese: "⚠️ 先前輸入的送達狀態未知。請先 /stop 或 /new，再傳送後續訊息；目前任務仍可能完成。",
		LangJapanese:           "⚠️ 前の入力の配信を確認できません。追加の入力前に /stop または /new を実行してください。現在のタスクは完了する場合があります。",
		LangSpanish:            "⚠️ La entrega de una entrada anterior es incierta. Usa /stop o /new antes de enviar más; la tarea actual puede terminar.",
	},
	MsgSteerQueueNotDelivered: {
		LangEnglish:            "⚠️ This queued message was not delivered because an earlier input has unconfirmed delivery. Use /stop or /new, then resend this message.",
		LangChinese:            "⚠️ 之前输入的送达状态未知，这条排队消息尚未发送。请先 /stop 或 /new，再重发此消息。",
		LangTraditionalChinese: "⚠️ 先前輸入的送達狀態未知，這則排隊訊息尚未傳送。請先 /stop 或 /new，再重新傳送此訊息。",
		LangJapanese:           "⚠️ 前の入力の配信が不明なため、この予約メッセージは未送信です。/stop または /new の後で再送してください。",
		LangSpanish:            "⚠️ Este mensaje en cola no se entregó porque una entrada anterior tiene entrega incierta. Usa /stop o /new y vuelve a enviarlo.",
	},
	MsgSteerWaiting: {
		LangEnglish:            "📨 Received — waiting for the agent to accept this input.",
		LangChinese:            "📨 已收到，正在等待 Agent 接收这条输入。",
		LangTraditionalChinese: "📨 已收到，正在等待 Agent 接收這則輸入。",
		LangJapanese:           "📨 受信しました。Agent がこの入力を受け付けるまで待機しています。",
		LangSpanish:            "📨 Recibido; esperando a que el agente acepte esta entrada.",
	},
	MsgSteerQueued: {
		LangEnglish:            "✅ Added to the running task.",
		LangChinese:            "✅ 已插入当前任务。",
		LangTraditionalChinese: "✅ 已插入目前任務。",
		LangJapanese:           "✅ 実行中のタスクに追加しました。",
		LangSpanish:            "✅ Añadido a la tarea en curso.",
	},
	MsgSteerStarted: {
		LangEnglish:            "✅ Previous task had already finished — started a new turn with this instead.",
		LangChinese:            "✅ 上一个任务已结束，这条已作为新一轮开始。",
		LangTraditionalChinese: "✅ 上一個任務已結束，這則已作為新一輪開始。",
		LangJapanese:           "✅ 前のタスクは既に終了していたため、この内容で新しいターンを開始しました。",
		LangSpanish:            "✅ La tarea anterior ya había terminado; se inició un nuevo turno con esto.",
	},
	MsgSteerHandled: {
		LangEnglish:            "✅ Handled by an extension (no model run).",
		LangChinese:            "✅ 已由扩展接管（未走模型）。",
		LangTraditionalChinese: "✅ 已由擴充接管（未走模型）。",
		LangJapanese:           "✅ 拡張機能が処理しました（モデル実行なし）。",
		LangSpanish:            "✅ Gestionado por una extensión (sin ejecución del modelo).",
	},

	MsgSteerFallbackQueue: {
		LangEnglish:            "📨 Steer not available for this message — queued for the next turn.",
		LangChinese:            "📨 当前消息无法 steer，已排入下一轮处理。",
		LangTraditionalChinese: "📨 目前訊息無法 steer，已排入下一輪處理。",
		LangJapanese:           "📨 このメッセージは steer できないため、次のターンに予約しました。",
		LangSpanish:            "📨 Steer no disponible para este mensaje — encolado para el próximo turno.",
	},
	MsgPsEmpty: {
		LangRussian:            "Использование: `/ps <message>`",
		LangEnglish:            "Usage: `/ps <message>`",
		LangChinese:            "用法：`/ps <消息>`",
		LangTraditionalChinese: "用法：`/ps <訊息>`",
		LangJapanese:           "使い方：`/ps <メッセージ>`",
		LangSpanish:            "Uso: `/ps <mensaje>`",
	},
	MsgPsNoSession: {
		LangRussian:            "Сейчас нет выполняемой задачи.",
		LangEnglish:            "No task is currently running.",
		LangChinese:            "当前没有正在执行的任务。",
		LangTraditionalChinese: "目前沒有正在執行的任務。",
		LangJapanese:           "現在実行中のタスクはありません。",
		LangSpanish:            "No hay ninguna tarea en ejecución.",
	},
	MsgBgQuestionPrefix: {
		LangEnglish:            "💬 Background #%d needs an answer. Use /fg %d to reply.",
		LangChinese:            "💬 后台任务 #%d 等你回答。用 /fg %d 切回后回复。",
		LangTraditionalChinese: "💬 背景任務 #%d 等你回答。用 /fg %d 切回後回覆。",
		LangJapanese:           "💬 バックグラウンド #%d が回答を待っています。/fg %d で戻って回答してください。",
		LangSpanish:            "💬 La tarea #%d espera una respuesta. Vuelve con /fg %d para responder.",
	},
	MsgTurnDeadlineExceeded: {
		LangEnglish:            "The turn exceeded its time limit (%v) and was stopped.",
		LangChinese:            "本轮任务已超过时限（%v），已停止。",
		LangTraditionalChinese: "本輪任務已超過時限（%v），已停止。",
		LangJapanese:           "制限時間（%v）を超えたため、このターンを停止しました。",
		LangSpanish:            "El turno superó el límite de tiempo (%v) y se detuvo.",
	},
	MsgFgPrevious: {
		LangEnglish:            "Return to conversation #%[1]d with /fg %[1]d.",
		LangChinese:            "用 /fg %[1]d 返回原会话 #%[1]d。",
		LangTraditionalChinese: "用 /fg %[1]d 返回原會話 #%[1]d。",
		LangJapanese:           "元の会話 #%[1]d には /fg %[1]d で戻れます。",
		LangSpanish:            "Vuelve a la conversación #%[1]d con /fg %[1]d.",
	},
	MsgBgStartHint: {
		LangEnglish:            "New foreground #%d. Return with /fg %d · View tasks with /bg list",
		LangChinese:            "新会话 #%d 已就绪。/fg %d 返回 · /bg list 查看任务",
		LangTraditionalChinese: "新會話 #%d 已就緒。/fg %d 返回 · /bg list 查看任務",
		LangJapanese:           "新しい会話 #%d を開始しました。/fg %d で戻る · /bg list で一覧を表示",
		LangSpanish:            "Nueva conversación #%d. Vuelve con /fg %d · Consulta las tareas con /bg list",
	},
	MsgBgWorkspaceHint: {
		LangEnglish:            "Tasks may share a working directory. Avoid editing the same files concurrently.",
		LangChinese:            "任务可能共用工作目录，请避免同时修改相同文件。",
		LangTraditionalChinese: "任務可能共用工作目錄，請避免同時修改相同檔案。",
		LangJapanese:           "作業ディレクトリを共有する場合があります。同じファイルの同時編集は避けてください。",
		LangSpanish:            "Las tareas pueden compartir el directorio de trabajo. Evita editar los mismos archivos a la vez.",
	},
	MsgBgResumeUnavailable: {
		LangEnglish:            "This conversation could not be resumed. A new agent session was started.",
		LangChinese:            "无法恢复原会话，已启动新的 Agent 会话。",
		LangTraditionalChinese: "無法恢復原會話，已啟動新的 Agent 會話。",
		LangJapanese:           "元の会話を再開できなかったため、新しいエージェントセッションを開始しました。",
		LangSpanish:            "No se pudo reanudar la conversación. Se inició una nueva sesión del agente.",
	},
	MsgBgDoneHeading: {
		LangEnglish:            "✅ [Background #%d] Completed",
		LangChinese:            "✅ [后台 #%d] 已完成",
		LangTraditionalChinese: "✅ [背景 #%d] 已完成",
		LangJapanese:           "✅ [バックグラウンド #%d] 完了",
		LangSpanish:            "✅ [Segundo plano #%d] Completada",
	},
	MsgBgFailedHeading: {
		LangEnglish:            "❌ [Background #%d] Task failed",
		LangChinese:            "❌ [后台 #%d] 任务失败",
		LangTraditionalChinese: "❌ [背景 #%d] 任務失敗",
		LangJapanese:           "❌ [バックグラウンド #%d] タスク失敗",
		LangSpanish:            "❌ [Segundo plano #%d] Tarea fallida",
	},
	MsgBgInterruptedHeading: {
		LangEnglish:            "⏸ [Background #%d] Interrupted",
		LangChinese:            "⏸ [后台 #%d] 已中断",
		LangTraditionalChinese: "⏸ [背景 #%d] 已中斷",
		LangJapanese:           "⏸ [バックグラウンド #%d] 中断",
		LangSpanish:            "⏸ [Segundo plano #%d] Interrumpida",
	},
	MsgBgDuration: {
		LangEnglish:            "Took %s",
		LangChinese:            "用时 %s",
		LangTraditionalChinese: "用時 %s",
		LangJapanese:           "所要時間 %s",
		LangSpanish:            "Duración de %s",
	},
	MsgBgSeconds: {
		LangEnglish: "%ds", LangChinese: "%d 秒", LangTraditionalChinese: "%d 秒",
		LangJapanese: "%d秒", LangSpanish: "%d s",
	},
	MsgBgUnderSecond: {
		LangEnglish: "under 1s", LangChinese: "不足 1 秒", LangTraditionalChinese: "不到 1 秒",
		LangJapanese: "1秒未満", LangSpanish: "menos de 1 s",
	},
	MsgBgElapsed: {
		LangEnglish:            "Elapsed %s",
		LangChinese:            "已运行 %s",
		LangTraditionalChinese: "已執行 %s",
		LangJapanese:           "%s 経過",
		LangSpanish:            "Tiempo transcurrido %s",
	},
	MsgBgResultQuestion: {
		LangEnglish:            "Question: %s",
		LangChinese:            "原问题：%s",
		LangTraditionalChinese: "原問題：%s",
		LangJapanese:           "質問：%s",
		LangSpanish:            "Pregunta: %s",
	},
	MsgBgResultActions: {
		LangEnglish:            "Continue with /fg %[1]d · Details /bg show %[1]d",
		LangChinese:            "/fg %[1]d 继续对话 · /bg show %[1]d 查看详情",
		LangTraditionalChinese: "/fg %[1]d 繼續對話 · /bg show %[1]d 查看詳情",
		LangJapanese:           "/fg %[1]d で会話を再開 · /bg show %[1]d で詳細を表示",
		LangSpanish:            "Continúa con /fg %[1]d · Detalles con /bg show %[1]d",
	},
	MsgBgInterruptedHint: {
		LangEnglish:            "The agent exited before returning a result. Continue from the saved conversation.",
		LangChinese:            "Agent 在返回结果前已停止。你可以从保存的会话继续。",
		LangTraditionalChinese: "Agent 在傳回結果前已停止。你可以從儲存的會話繼續。",
		LangJapanese:           "結果を返す前にエージェントが停止しました。保存された会話から再開できます。",
		LangSpanish:            "El agente se detuvo antes de devolver un resultado. Puedes continuar desde la conversación guardada.",
	},
	MsgBgFailureEmpty: {
		LangEnglish:            "The agent reported a failure without further details.",
		LangChinese:            "Agent 报告任务失败，未提供具体原因。",
		LangTraditionalChinese: "Agent 回報任務失敗，未提供具體原因。",
		LangJapanese:           "エージェントが失敗を報告しましたが、詳細はありません。",
		LangSpanish:            "El agente informó de un fallo sin más detalles.",
	},
	MsgBgForeground: {
		LangEnglish:            "Foreground #%d",
		LangChinese:            "当前前台 #%d",
		LangTraditionalChinese: "目前前景 #%d",
		LangJapanese:           "現在の会話 #%d",
		LangSpanish:            "En primer plano #%d",
	},
	MsgBgNeedsAttention: {
		LangEnglish:            "Needs your attention",
		LangChinese:            "等待处理",
		LangTraditionalChinese: "等待處理",
		LangJapanese:           "対応が必要です",
		LangSpanish:            "Requieren tu atención",
	},
	MsgBgRunningGroup: {
		LangEnglish:            "Running",
		LangChinese:            "运行中",
		LangTraditionalChinese: "執行中",
		LangJapanese:           "実行中",
		LangSpanish:            "En ejecución",
	},
	MsgBgWaitingInput: {
		LangEnglish:            "waiting for an answer",
		LangChinese:            "等待回答",
		LangTraditionalChinese: "等待回答",
		LangJapanese:           "回答待ち",
		LangSpanish:            "esperando respuesta",
	},
	MsgBgArchive: {
		LangEnglish:            "archived",
		LangChinese:            "已归档",
		LangTraditionalChinese: "已封存",
		LangJapanese:           "アーカイブ済み",
		LangSpanish:            "archivada",
	},
	MsgBgRecent: {
		LangEnglish:            "Recent conversations",
		LangChinese:            "最近会话",
		LangTraditionalChinese: "最近會話",
		LangJapanese:           "最近の会話",
		LangSpanish:            "Conversaciones recientes",
	},
	MsgBgHistoryTitle: {
		LangEnglish:            "Background history · %d/%d",
		LangChinese:            "后台任务历史 · %d/%d",
		LangTraditionalChinese: "背景任務歷史 · %d/%d",
		LangJapanese:           "バックグラウンドの履歴 · %d/%d",
		LangSpanish:            "Historial de tareas · %d/%d",
	},
	MsgBgHistoryUsage: {
		LangEnglish:            "Usage: /bg history [page]",
		LangChinese:            "用法：/bg history [页码]",
		LangTraditionalChinese: "用法：/bg history [頁碼]",
		LangJapanese:           "使い方：/bg history [ページ]",
		LangSpanish:            "Uso: /bg history [página]",
	},
	MsgBgShowUsage: {
		LangEnglish:            "Usage: /bg show <n>",
		LangChinese:            "用法：/bg show <序号>",
		LangTraditionalChinese: "用法：/bg show <序號>",
		LangJapanese:           "使い方：/bg show <番号>",
		LangSpanish:            "Uso: /bg show <n>",
	},
	MsgBgDeliveryUncertain: {
		LangEnglish:            "delivery unconfirmed",
		LangChinese:            "结果送达未确认",
		LangTraditionalChinese: "結果送達未確認",
		LangJapanese:           "結果の配信未確認",
		LangSpanish:            "entrega sin confirmar",
	},
	MsgBgDeliveryFailed: {
		LangEnglish:            "delivery failed",
		LangChinese:            "结果发送失败",
		LangTraditionalChinese: "結果傳送失敗",
		LangJapanese:           "結果の送信失敗",
		LangSpanish:            "error de entrega",
	},
	MsgBgActiveItem: {
		LangEnglish:            "#%d [%s] %s elapsed · %s",
		LangChinese:            "#%d [%s] 已运行 %s · %s",
		LangTraditionalChinese: "#%d [%s] 已執行 %s · %s",
		LangJapanese:           "#%d [%s] %s 経過 · %s",
		LangSpanish:            "#%d [%s] tiempo transcurrido %s · %s",
	},
	MsgBgDisabled: {
		LangEnglish:            "Background tasks are disabled in this deployment.",
		LangChinese:            "当前部署已禁用后台任务功能。",
		LangTraditionalChinese: "目前部署已停用背景任務功能。",
		LangJapanese:           "この環境ではバックグラウンドタスクが無効です。",
		LangSpanish:            "Las tareas en segundo plano están desactivadas en esta instalación.",
	},
	MsgBgAgentNoConcurrency: {
		LangEnglish:            "This agent cannot keep the running task alive while starting a new session, so /bg is unavailable. Stop the task and use /new instead.",
		LangChinese:            "当前 agent 无法在保留运行中任务的同时再开一个新会话，因此不能使用 /bg。请先停止任务，再用 /new。",
		LangTraditionalChinese: "目前 agent 無法在保留執行中任務的同時再開一個新會話，因此無法使用 /bg。請先停止任務，再用 /new。",
		LangJapanese:           "この agent は実行中のタスクを維持したまま新しいセッションを開始できないため、/bg は使用できません。タスクを停止してから /new を使ってください。",
		LangSpanish:            "Este agente no puede mantener la tarea en ejecución mientras inicia una sesión nueva, así que /bg no está disponible. Detén la tarea y usa /new.",
	},
	MsgBgNoRunningTask: {
		LangEnglish:            "There is no running task to move to the background. Use /new to start a fresh conversation.",
		LangChinese:            "当前没有正在运行的任务可以转入后台。用 /new 开一个新会话。",
		LangTraditionalChinese: "目前沒有正在執行的任務可以轉入背景。用 /new 開一個新會話。",
		LangJapanese:           "バックグラウンドに移動できる実行中のタスクがありません。新しい会話を始めるには /new を使ってください。",
		LangSpanish:            "No hay ninguna tarea en ejecución para pasar a segundo plano. Usa /new para iniciar una conversación nueva.",
	},
	MsgBgTransferred: {
		LangEnglish:            "[Background #%d] Task moved to the background. You’ll be notified when it finishes.\n%s",
		LangChinese:            "[后台 #%d] 任务已转入后台，完成后会通知你。\n%s",
		LangTraditionalChinese: "[背景 #%d] 任務已轉入背景，完成後會通知你。\n%s",
		LangJapanese:           "[バックグラウンド #%d] タスクを移動しました。完了時に通知します。\n%s",
		LangSpanish:            "[Segundo plano #%d] Tarea en segundo plano. Recibirás un aviso cuando termine.\n%s",
	},
	MsgBgQueuedRetained: {
		LangEnglish:            "%d queued message(s) stayed with background task #%d.",
		LangChinese:            "%d 条排队消息保留在后台任务 #%d 中。",
		LangTraditionalChinese: "%d 條排隊訊息保留在背景任務 #%d 中。",
		LangJapanese:           "%d 件のキュー済みメッセージはバックグラウンドタスク #%d に残りました。",
		LangSpanish:            "%d mensaje(s) en cola permanecen con la tarea en segundo plano #%d.",
	},
	MsgBgLimitReached: {
		LangEnglish:            "Background task limit reached (%d). Check /bg list or stop a task with /bg stop <n>.",
		LangChinese:            "后台任务已达上限（%d）。用 /bg list 查看，或用 /bg stop <序号> 停止一个任务。",
		LangTraditionalChinese: "背景任務已達上限（%d）。用 /bg list 查看，或用 /bg stop <序號> 停止一個任務。",
		LangJapanese:           "バックグラウンドタスクの上限（%d）に達しました。/bg list で確認し、/bg stop <番号> で停止できます。",
		LangSpanish:            "Se alcanzó el límite de tareas en segundo plano (%d). Consulta /bg list o detén una tarea con /bg stop <n>.",
	},
	MsgBgUsage: {
		LangEnglish:            "/bg · /bg list · /bg show <n> · /bg history [page] · /bg stop <n> · /bg allow|deny <n> · /fg [n]",
		LangChinese:            "/bg · /bg list · /bg show <序号> · /bg history [页码] · /bg stop <序号> · /bg allow|deny <序号> · /fg [序号]",
		LangTraditionalChinese: "/bg · /bg list · /bg show <序號> · /bg history [頁碼] · /bg stop <序號> · /bg allow|deny <序號> · /fg [序號]",
		LangJapanese:           "/bg · /bg list · /bg show <番号> · /bg history [ページ] · /bg stop <番号> · /bg allow|deny <番号> · /fg [番号]",
		LangSpanish:            "/bg · /bg list · /bg show <n> · /bg history [página] · /bg stop <n> · /bg allow|deny <n> · /fg [n]",
	},
	MsgBgStopUsage: {
		LangEnglish:            "Usage: `/bg stop <n>`",
		LangChinese:            "用法：`/bg stop <序号>`",
		LangTraditionalChinese: "用法：`/bg stop <序號>`",
		LangJapanese:           "使い方：`/bg stop <番号>`",
		LangSpanish:            "Uso: `/bg stop <n>`",
	},
	MsgBgAllowUsage: {
		LangEnglish:            "Usage: `/bg allow <n>` or `/bg deny <n>`",
		LangChinese:            "用法：`/bg allow <序号>` 或 `/bg deny <序号>`",
		LangTraditionalChinese: "用法：`/bg allow <序號>` 或 `/bg deny <序號>`",
		LangJapanese:           "使い方：`/bg allow <番号>` または `/bg deny <番号>`",
		LangSpanish:            "Uso: `/bg allow <n>` o `/bg deny <n>`",
	},
	MsgBgListTitle: {
		LangEnglish:            "Background tasks · %s",
		LangChinese:            "后台任务 · %s",
		LangTraditionalChinese: "背景任務 · %s",
		LangJapanese:           "バックグラウンドタスク · %s",
		LangSpanish:            "Tareas en segundo plano · %s",
	},
	MsgBgListEmpty: {
		LangEnglish:            "No background tasks. Use `/bg` while a task is running to move it to the background.",
		LangChinese:            "没有后台任务。在任务运行中使用 `/bg` 可将其转入后台。",
		LangTraditionalChinese: "沒有背景任務。在任務執行中使用 `/bg` 可將其轉入背景。",
		LangJapanese:           "バックグラウンドタスクはありません。実行中に `/bg` を使うとバックグラウンドへ移動できます。",
		LangSpanish:            "No hay tareas en segundo plano. Usa `/bg` mientras una tarea se ejecuta para moverla a segundo plano.",
	},
	MsgBgListItem: {
		LangEnglish:            "#%d [%s] %s ago · %s",
		LangChinese:            "#%d [%s] %s前 · %s",
		LangTraditionalChinese: "#%d [%s] %s前 · %s",
		LangJapanese:           "#%d [%s] %s前 · %s",
		LangSpanish:            "#%d [%s] hace %s · %s",
	},
	MsgBgNotFound: {
		LangEnglish:            "Background task #%d not found.",
		LangChinese:            "未找到后台任务 #%d。",
		LangTraditionalChinese: "找不到背景任務 #%d。",
		LangJapanese:           "バックグラウンドタスク #%d が見つかりません。",
		LangSpanish:            "No se encontró la tarea en segundo plano #%d.",
	},
	MsgBgAlreadyForeground: {
		LangEnglish:            "Task #%d is already in the foreground.",
		LangChinese:            "任务 #%d 已经在前台。",
		LangTraditionalChinese: "任務 #%d 已經在前景。",
		LangJapanese:           "タスク #%d はすでに前面にあります。",
		LangSpanish:            "La tarea #%d ya está en primer plano.",
	},
	MsgBgStopped: {
		LangEnglish:            "Background task #%d stopped. Use `/fg %d` to resume the conversation later.",
		LangChinese:            "后台任务 #%d 已停止。之后可用 `/fg %d` 继续该会话。",
		LangTraditionalChinese: "背景任務 #%d 已停止。之後可用 `/fg %d` 繼續該會話。",
		LangJapanese:           "バックグラウンドタスク #%d を停止しました。後で `/fg %d` で会話を再開できます。",
		LangSpanish:            "Tarea en segundo plano #%d detenida. Usa `/fg %d` para reanudar la conversación más tarde.",
	},
	MsgBgStopForeground: {
		LangEnglish:            "That task is in the foreground. Use `/stop` instead.",
		LangChinese:            "该任务在前台，请改用 `/stop`。",
		LangTraditionalChinese: "該任務在前景，請改用 `/stop`。",
		LangJapanese:           "そのタスクは前面にあります。代わりに `/stop` を使ってください。",
		LangSpanish:            "Esa tarea está en primer plano. Usa `/stop` en su lugar.",
	},
	MsgBgNoLiveTask: {
		LangEnglish:            "Background task #%d has no live process.",
		LangChinese:            "后台任务 #%d 没有正在运行的进程。",
		LangTraditionalChinese: "背景任務 #%d 沒有正在執行的程序。",
		LangJapanese:           "バックグラウンドタスク #%d には実行中のプロセスがありません。",
		LangSpanish:            "La tarea en segundo plano #%d no tiene un proceso activo.",
	},
	MsgBgNoPendingPermission: {
		LangEnglish:            "No permission request is waiting for that task.",
		LangChinese:            "该任务没有待处理的权限请求。",
		LangTraditionalChinese: "該任務沒有待處理的權限請求。",
		LangJapanese:           "そのタスクに保留中の権限リクエストはありません。",
		LangSpanish:            "Esa tarea no tiene ninguna solicitud de permiso pendiente.",
	},
	MsgBgQuestionNeedsFg: {
		LangEnglish:            "Task #%d is waiting for an answer. Use `/fg %d` and answer there.",
		LangChinese:            "任务 #%d 正在等待回答，用 `/fg %d` 切回后回答。",
		LangTraditionalChinese: "任務 #%d 正在等待回答，用 `/fg %d` 切回後回答。",
		LangJapanese:           "タスク #%d は回答待ちです。`/fg %d` で戻って回答してください。",
		LangSpanish:            "La tarea #%d espera una respuesta. Usa `/fg %d` y responde allí.",
	},
	MsgBgAllowed: {
		LangEnglish:            "✅ Allowed for background task #%d.",
		LangChinese:            "✅ 已允许后台任务 #%d。",
		LangTraditionalChinese: "✅ 已允許背景任務 #%d。",
		LangJapanese:           "✅ バックグラウンドタスク #%d を許可しました。",
		LangSpanish:            "✅ Permitido para la tarea en segundo plano #%d.",
	},
	MsgBgDenied: {
		LangEnglish:            "❌ Denied for background task #%d.",
		LangChinese:            "❌ 已拒绝后台任务 #%d。",
		LangTraditionalChinese: "❌ 已拒絕背景任務 #%d。",
		LangJapanese:           "❌ バックグラウンドタスク #%d を拒否しました。",
		LangSpanish:            "❌ Denegado para la tarea en segundo plano #%d.",
	},
	MsgFgUsage: {
		LangEnglish:            "Usage: `/fg <n>` (see `/bg list`)",
		LangChinese:            "用法：`/fg <序号>`（见 `/bg list`）",
		LangTraditionalChinese: "用法：`/fg <序號>`（見 `/bg list`）",
		LangJapanese:           "使い方：`/fg <番号>`（`/bg list` を参照）",
		LangSpanish:            "Uso: `/fg <n>` (ver `/bg list`)",
	},
	MsgFgSwitched: {
		LangEnglish:            "Switched to task #%d.",
		LangChinese:            "已切回任务 #%d。",
		LangTraditionalChinese: "已切回任務 #%d。",
		LangJapanese:           "タスク #%d に切り替えました。",
		LangSpanish:            "Cambiado a la tarea #%d.",
	},
	MsgFgQuestion: {
		LangEnglish:            "Question: %s",
		LangChinese:            "当时的问题：%s",
		LangTraditionalChinese: "當時的問題：%s",
		LangJapanese:           "質問: %s",
		LangSpanish:            "Pregunta: %s",
	},
	MsgFgResumeHint: {
		LangEnglish:            "The next message will resume this conversation.",
		LangChinese:            "下一条消息会恢复该会话。",
		LangTraditionalChinese: "下一條訊息會恢復該會話。",
		LangJapanese:           "次のメッセージでこの会話を再開します。",
		LangSpanish:            "El siguiente mensaje reanudará esta conversación.",
	},
	MsgBgStatusRunning: {
		LangEnglish:            "running",
		LangChinese:            "运行中",
		LangTraditionalChinese: "執行中",
		LangJapanese:           "実行中",
		LangSpanish:            "en ejecución",
	},
	MsgBgStatusWaitingPermission: {
		LangEnglish:            "waiting for permission",
		LangChinese:            "等待权限",
		LangTraditionalChinese: "等待權限",
		LangJapanese:           "権限待ち",
		LangSpanish:            "esperando permiso",
	},
	MsgBgStatusCompleted: {
		LangEnglish:            "completed",
		LangChinese:            "已完成",
		LangTraditionalChinese: "已完成",
		LangJapanese:           "完了",
		LangSpanish:            "completada",
	},
	MsgBgStatusFailed: {
		LangEnglish:            "failed",
		LangChinese:            "失败",
		LangTraditionalChinese: "失敗",
		LangJapanese:           "失敗",
		LangSpanish:            "fallida",
	},
	MsgBgStatusStopped: {
		LangEnglish:            "stopped",
		LangChinese:            "已停止",
		LangTraditionalChinese: "已停止",
		LangJapanese:           "停止済み",
		LangSpanish:            "detenida",
	},
	MsgBgStatusInterrupted: {
		LangEnglish:            "interrupted",
		LangChinese:            "已中断",
		LangTraditionalChinese: "已中斷",
		LangJapanese:           "中断",
		LangSpanish:            "interrumpida",
	},
	MsgBgStatusIdle: {
		LangEnglish:            "idle",
		LangChinese:            "空闲",
		LangTraditionalChinese: "閒置",
		LangJapanese:           "待機中",
		LangSpanish:            "inactiva",
	},
	MsgBgUnknownQuestion: {
		LangEnglish:            "(question unavailable)",
		LangChinese:            "（问题不可用）",
		LangTraditionalChinese: "（問題不可用）",
		LangJapanese:           "（質問は利用できません）",
		LangSpanish:            "(pregunta no disponible)",
	},
	MsgBgContinueButton: {
		LangEnglish:            "Continue conversation",
		LangChinese:            "继续对话",
		LangTraditionalChinese: "繼續對話",
		LangJapanese:           "会話を再開",
		LangSpanish:            "Continuar conversación",
	},
	MsgBgDetailsButton: {
		LangEnglish:            "View details",
		LangChinese:            "查看详情",
		LangTraditionalChinese: "查看詳情",
		LangJapanese:           "詳細を表示",
		LangSpanish:            "Ver detalles",
	},
	MsgBgResultEmpty: {
		LangEnglish:            "The agent finished with no output.",
		LangChinese:            "任务已结束，Agent 没有返回文字。",
		LangTraditionalChinese: "任務已結束，Agent 沒有回傳文字。",
		LangJapanese:           "（完了しましたが出力はありません）",
		LangSpanish:            "(completada sin salida)",
	},
	MsgBgPermissionPrefix: {
		LangEnglish:            "⚠️ Background task #%[1]d needs permission. Use /bg allow %[1]d or /bg deny %[1]d, or switch with /fg %[2]d.",
		LangChinese:            "⚠️ 后台任务 #%[1]d 需要权限。用 /bg allow %[1]d 允许，/bg deny %[1]d 拒绝，或 /fg %[2]d 切回。",
		LangTraditionalChinese: "⚠️ 背景任務 #%[1]d 需要權限。用 /bg allow %[1]d 允許，/bg deny %[1]d 拒絕，或 /fg %[2]d 切回。",
		LangJapanese:           "⚠️ バックグラウンド #%[1]d が権限を要求しています。/bg allow %[1]d で許可、/bg deny %[1]d で拒否、/fg %[2]d で戻ります。",
		LangSpanish:            "⚠️ La tarea #%[1]d necesita permiso. Usa /bg allow %[1]d para permitir, /bg deny %[1]d para denegar o /fg %[2]d para volver.",
	},
	MsgBgMultiplePending: {
		LangEnglish:            "Multiple background tasks are waiting for permission. Use `/bg allow <n>` or `/bg deny <n>`.",
		LangChinese:            "多个后台任务在等待权限。请用 `/bg allow <序号>` 或 `/bg deny <序号>`。",
		LangTraditionalChinese: "多個背景任務在等待權限。請用 `/bg allow <序號>` 或 `/bg deny <序號>`。",
		LangJapanese:           "複数のバックグラウンドタスクが権限を待っています。`/bg allow <番号>` または `/bg deny <番号>` を使ってください。",
		LangSpanish:            "Varias tareas en segundo plano esperan permiso. Usa `/bg allow <n>` o `/bg deny <n>`.",
	},
	MsgBgSwitchOwnedByTask: {
		LangEnglish:            "That session belongs to background task #%d. Use `/fg %d` instead.",
		LangChinese:            "该会话属于后台任务 #%d，请改用 `/fg %d`。",
		LangTraditionalChinese: "該會話屬於背景任務 #%d，請改用 `/fg %d`。",
		LangJapanese:           "そのセッションはバックグラウンドタスク #%d に属します。代わりに `/fg %d` を使ってください。",
		LangSpanish:            "Esa sesión pertenece a la tarea en segundo plano #%d. Usa `/fg %d` en su lugar.",
	},
	MsgWhoamiTitle: {
		LangRussian:            "🪪 **Ваши данные**",
		LangEnglish:            "🪪 **Your Identity**",
		LangChinese:            "🪪 **你的身份信息**",
		LangTraditionalChinese: "🪪 **你的身分資訊**",
		LangJapanese:           "🪪 **あなたの身元情報**",
		LangSpanish:            "🪪 **Tu identidad**",
	},
	MsgWhoamiCardTitle: {
		LangRussian:            "Ваши данные",
		LangEnglish:            "Your Identity",
		LangChinese:            "你的身份信息",
		LangTraditionalChinese: "你的身分資訊",
		LangJapanese:           "あなたの身元情報",
		LangSpanish:            "Tu identidad",
	},
	MsgWhoamiName: {
		LangRussian:            "Имя",
		LangEnglish:            "Name",
		LangChinese:            "名称",
		LangTraditionalChinese: "名稱",
		LangJapanese:           "名前",
		LangSpanish:            "Nombre",
	},
	MsgWhoamiPlatform: {
		LangRussian:            "Платформа",
		LangEnglish:            "Platform",
		LangChinese:            "平台",
		LangTraditionalChinese: "平台",
		LangJapanese:           "プラットフォーム",
		LangSpanish:            "Plataforma",
	},
	MsgWhoamiUsage: {
		LangRussian:            "💡 Используйте указанный выше `User ID` в полях `allow_from` и `admin_from` файла `config.toml`.",
		LangEnglish:            "💡 Use the `User ID` above for `allow_from` and `admin_from` in your `config.toml`.",
		LangChinese:            "💡 可将上方 `User ID` 填入 `config.toml` 的 `allow_from` 或 `admin_from` 中。",
		LangTraditionalChinese: "💡 可將上方 `User ID` 填入 `config.toml` 的 `allow_from` 或 `admin_from` 中。",
		LangJapanese:           "💡 上記の `User ID` を `config.toml` の `allow_from` や `admin_from` に設定してください。",
		LangSpanish:            "💡 Usa el `User ID` de arriba para `allow_from` y `admin_from` en tu `config.toml`.",
	},
	MsgRelayNoBinding: {
		LangRussian: "В этом чате нет связи с другим ботом.\nИспользуйте `/bind <project>`, чтобы подключить другого бота.\n<project> — имя проекта из config.toml.",
		LangEnglish: "No relay binding in this chat.\nUse `/bind <project>` to bind another bot.\nThe <project> is the project name from your config.toml.",
		LangChinese: "当前群聊没有中继绑定。\n使用 `/bind <项目名>` 绑定另一个机器人。\n<项目名> 是 config.toml 中 [[projects]] 的 name 字段。",
	},
	MsgRelayBound: {
		LangRussian: "Текущая связь с ботами: %s",
		LangEnglish: "Current relay binding: %s",
		LangChinese: "当前中继绑定: %s",
	},
	MsgRelayPartial: {
		LangRussian:            "⏳ Другой бот ещё работает — время ожидания передачи истекло до получения итогового ответа.\n\nПромежуточный результат:\n---\n%s",
		LangEnglish:            "⏳ The other bot is still working — this relay timed out before it produced a final answer.\n\nPartial output so far:\n---\n%s",
		LangChinese:            "⏳ 对方仍在运行 —— 本次中继在它给出最终结果前超时了。\n\n目前的片段输出：\n---\n%s",
		LangTraditionalChinese: "⏳ 對方仍在執行 —— 本次中繼在它給出最終結果前逾時了。\n\n目前的片段輸出：\n---\n%s",
		LangJapanese:           "⏳ 相手はまだ実行中です —— 最終結果が出る前に中継がタイムアウトしました。\n\n現時点の部分的な出力：\n---\n%s",
		LangSpanish:            "⏳ El otro bot sigue trabajando: este relay agotó el tiempo antes de dar una respuesta final.\n\nSalida parcial hasta ahora:\n---\n%s",
	},
	MsgRelayUsage: {
		LangRussian: "Использование:\n  /bind <project>  — связать с другим ботом в этой группе\n  /bind remove     — удалить связь\n  /bind            — показать текущую связь\n\n<project> — имя проекта из [[projects]] в config.toml.",
		LangEnglish: "Usage:\n  /bind <project>  — bind with another bot in this group\n  /bind remove     — remove binding\n  /bind            — show current binding\n\n<project> is the project name from config.toml [[projects]].",
		LangChinese: "用法:\n  /bind <项目名>  — 绑定群聊中的另一个机器人\n  /bind remove    — 解除绑定\n  /bind           — 查看当前绑定\n\n<项目名> 是 config.toml 中 [[projects]] 的 name 字段。",
	},
	MsgRelayNotAvailable: {
		LangRussian: "Обмен между ботами недоступен. Убедитесь, что настроено несколько проектов.",
		LangEnglish: "Relay is not available. Make sure you have multiple projects configured.",
		LangChinese: "中继功能不可用。请确保配置了多个项目。",
	},
	MsgRelayUnbound: {
		LangRussian: "Связь между ботами удалена.",
		LangEnglish: "Relay binding removed.",
		LangChinese: "中继绑定已解除。",
	},
	MsgRelayBindSelf: {
		LangRussian: "Нельзя связать бота с самим собой. Укажите другой проект.",
		LangEnglish: "Cannot bind to yourself. Specify a different project.",
		LangChinese: "不能绑定自己，请指定另一个项目。",
	},
	MsgRelayNotFound: {
		LangRussian: "Проект %q не найден. Доступные проекты: %s",
		LangEnglish: "Project %q not found. Available projects: %s",
		LangChinese: "项目 %q 不存在。可用的项目: %s",
	},
	MsgRelayNoTarget: {
		LangRussian: "Проект %q не найден. Другие проекты не настроены.",
		LangEnglish: "Project %q not found. No other projects are configured.",
		LangChinese: "项目 %q 不存在。没有配置其他项目。",
	},
	MsgRelayBindRemoved: {
		LangRussian:            "✅ %s удалён из связей",
		LangEnglish:            "✅ Removed %s from binding",
		LangChinese:            "✅ 已从绑定中移除 %s",
		LangTraditionalChinese: "✅ 已從綁定中移除 %s",
		LangJapanese:           "✅ %s をバインドから削除しました",
		LangSpanish:            "✅ Eliminado %s del enlace",
	},
	MsgRelayBindNotFound: {
		LangRussian:            "❌ %s не подключён или связь не существует",
		LangEnglish:            "❌ %s is not bound or binding does not exist",
		LangChinese:            "❌ %s 未绑定或绑定不存在",
		LangTraditionalChinese: "❌ %s 未綁定或綁定不存在",
		LangJapanese:           "❌ %s はバインドされていないか、バインドが存在しません",
		LangSpanish:            "❌ %s no está vinculado o el enlace no existe",
	},
	MsgRelayBindSuccess: {
		LangRussian:            "✅ Связь установлена! Подключено к текущей группе: %s\n\nТеперь можно попросить этого бота обратиться к %s.\nПример: «Спроси %s о ...»",
		LangEnglish:            "✅ Bind successful! Current group bound: %s\n\nYou can now ask this bot to communicate with %s.\nExample: \"Ask %s about ...\"",
		LangChinese:            "✅ 绑定成功！当前群组已绑定: %s\n\n你现在可以让本机器人去询问 %s。\n示例：\"帮我问一下 %s ...\"",
		LangTraditionalChinese: "✅ 綁定成功！當前群組已綁定: %s\n\n你現在可以讓本機器人去詢問 %s。\n示例：\"幫我問一下 %s ...\"",
		LangJapanese:           "✅ バインド成功！現在のグループ: %s\n\nこのボットに %s への問い合わせを依頼できます。\n例：「%s に...を聞いて」",
		LangSpanish:            "✅ ¡Enlace exitoso! Grupo actual: %s\n\nAhora puede pedir a este bot que consulte a %s.\nEjemplo: \"Pregunta a %s sobre ...\"",
	},
	MsgRelaySetupHint: {
		LangRussian:            "\n\n⚠️ Этот агент не подключает инструкции cc-connect автоматически.\nВыполните `/bind setup` или `/cron setup`, чтобы записать инструкции в %s.",
		LangEnglish:            "\n\n⚠️ This agent does not auto-inject cc-connect instructions.\nPlease run `/bind setup` or `/cron setup` to write instructions to %s.",
		LangChinese:            "\n\n⚠️ 当前 agent 不会自动注入 cc-connect 指令。\n请运行 `/bind setup` 或 `/cron setup` 将指令写入 %s。",
		LangTraditionalChinese: "\n\n⚠️ 當前 agent 不會自動注入 cc-connect 指令。\n請執行 `/bind setup` 或 `/cron setup` 將指令寫入 %s。",
		LangJapanese:           "\n\n⚠️ このエージェントは cc-connect の指示を自動注入しません。\n`/bind setup` または `/cron setup` を実行して %s に指示を書き込んでください。",
		LangSpanish:            "\n\n⚠️ Este agente no inyecta automáticamente las instrucciones de cc-connect.\nEjecute `/bind setup` o `/cron setup` para escribirlas en %s.",
	},
	MsgRelaySetupOK: {
		LangRussian:            "✅ Инструкции cc-connect записаны в %s\nТеперь агент может обмениваться сообщениями с ботами, использовать cron и отправлять вложения в чат.",
		LangEnglish:            "✅ cc-connect instructions written to %s\nThe agent can now use relay, cron, and attachment send-back.",
		LangChinese:            "✅ cc-connect 指令已写入 %s\nagent 现在可以使用中继、定时任务和附件回传功能了。",
		LangTraditionalChinese: "✅ cc-connect 指令已寫入 %s\nagent 現在可以使用中繼、定時任務和附件回傳功能了。",
		LangJapanese:           "✅ cc-connect の指示を %s に書き込みました。\nエージェントがリレー、cron、添付ファイル返送を使えるようになりました。",
		LangSpanish:            "✅ Instrucciones de cc-connect escritas en %s\nEl agente ahora puede usar relay, cron y reenvío de adjuntos.",
	},
	MsgRelaySetupExists: {
		LangRussian:            "ℹ️ Инструкции cc-connect уже есть в %s — изменений нет.",
		LangEnglish:            "ℹ️ cc-connect instructions already exist in %s — no changes made.",
		LangChinese:            "ℹ️ cc-connect 指令已存在于 %s 中，无需重复写入。",
		LangTraditionalChinese: "ℹ️ cc-connect 指令已存在於 %s 中，無需重複寫入。",
		LangJapanese:           "ℹ️ cc-connect の指示は既に %s に存在します。変更はありません。",
		LangSpanish:            "ℹ️ Las instrucciones de cc-connect ya existen en %s — sin cambios.",
	},
	MsgRelaySetupNoMemory: {
		LangRussian:            "❌ Этот агент не поддерживает файлы инструкций.",
		LangEnglish:            "❌ This agent does not support instruction files.",
		LangChinese:            "❌ 当前 agent 不支持指令文件。",
		LangTraditionalChinese: "❌ 當前 agent 不支持指令檔案。",
		LangJapanese:           "❌ このエージェントは指示ファイルをサポートしていません。",
		LangSpanish:            "❌ Este agente no soporta archivos de instrucciones.",
	},
	MsgSetupNative: {
		LangRussian:            "✅ Этот агент поддерживает инструкции cc-connect напрямую — настройка не нужна.",
		LangEnglish:            "✅ This agent natively supports cc-connect instructions — no setup needed.",
		LangChinese:            "✅ 当前 agent 已原生支持 cc-connect 指令，无需额外配置。",
		LangTraditionalChinese: "✅ 當前 agent 已原生支持 cc-connect 指令，無需額外配置。",
		LangJapanese:           "✅ このエージェントは cc-connect の指示をネイティブサポートしています。セットアップ不要です。",
		LangSpanish:            "✅ Este agente soporta nativamente las instrucciones de cc-connect — no se necesita configuración.",
	},
	MsgCronSetupOK: {
		LangRussian:            "✅ Инструкции cc-connect записаны в %s\nТеперь агент может обмениваться сообщениями с ботами, использовать cron и отправлять вложения в чат.",
		LangEnglish:            "✅ cc-connect instructions written to %s\nThe agent can now use relay, cron, and attachment send-back.",
		LangChinese:            "✅ cc-connect 指令已写入 %s\nagent 现在可以使用中继、定时任务和附件回传功能了。",
		LangTraditionalChinese: "✅ cc-connect 指令已寫入 %s\nagent 現在可以使用中繼、定時任務和附件回傳功能了。",
		LangJapanese:           "✅ cc-connect の指示を %s に書き込みました。\nエージェントがリレー、cron、添付ファイル返送を使えるようになりました。",
		LangSpanish:            "✅ Instrucciones de cc-connect escritas en %s\nEl agente ahora puede usar relay, cron y reenvío de adjuntos.",
	},
	MsgSearchUsage: {
		LangRussian:            "Использование: /search <keyword>\nПоиск по именам, ID и сохранённой истории сессий.",
		LangEnglish:            "Usage: /search <keyword>\nSearch session names, IDs and saved history.",
		LangChinese:            "用法: /search <关键词>\n搜索会话名称、ID 和已保存历史。",
		LangTraditionalChinese: "用法: /search <關鍵詞>\n搜尋會話名稱、ID 和已儲存歷史。",
		LangJapanese:           "使い方: /search <キーワード>\nセッション名・ID・保存済み履歴で検索。",
		LangSpanish:            "Uso: /search <palabra_clave>\nBuscar nombres, IDs e historial guardado.",
	},
	MsgSearchError: {
		LangRussian:            "❌ Ошибка поиска: %v",
		LangEnglish:            "❌ Search error: %v",
		LangChinese:            "❌ 搜索失败: %v",
		LangTraditionalChinese: "❌ 搜尋失敗: %v",
		LangJapanese:           "❌ 検索エラー: %v",
		LangSpanish:            "❌ Error de búsqueda: %v",
	},
	MsgSearchNoResult: {
		LangRussian:            "Сессии, соответствующие %q, не найдены",
		LangEnglish:            "No sessions found matching %q",
		LangChinese:            "没有找到匹配 %q 的会话",
		LangTraditionalChinese: "沒有找到匹配 %q 的會話",
		LangJapanese:           "%q に一致するセッションが見つかりません",
		LangSpanish:            "No se encontraron sesiones que coincidan con %q",
	},
	MsgSearchResult: {
		LangRussian:            "🔍 Найдено сессий: %d, запрос: %q:",
		LangEnglish:            "🔍 Found %d session(s) matching %q:",
		LangChinese:            "🔍 找到 %d 个匹配 %q 的会话:",
		LangTraditionalChinese: "🔍 找到 %d 個匹配 %q 的會話:",
		LangJapanese:           "🔍 %d 件のセッションが %q に一致:",
		LangSpanish:            "🔍 Se encontraron %d sesiones que coinciden con %q:",
	},
	MsgSearchScope: {
		LangRussian:            "Поиск по истории охватывает сохранённые сообщения этого диалога в текущей рабочей области.",
		LangEnglish:            "History matches cover saved messages in this conversation and workspace.",
		LangChinese:            "历史搜索范围：当前聊天和工作区内已保存的消息。",
		LangTraditionalChinese: "歷史搜尋範圍：目前聊天與工作區內已儲存的訊息。",
		LangJapanese:           "履歴検索はこの会話・ワークスペースの保存済みメッセージが対象です。",
		LangSpanish:            "El historial se limita a los mensajes guardados de esta conversación y espacio de trabajo.",
	},
	MsgSearchMore: {
		LangRussian:            "Показано совпадений: %d из %d. Уточните запрос, чтобы увидеть другие сессии.",
		LangEnglish:            "Showing %d of %d matches. Refine your search to see other sessions.",
		LangChinese:            "显示 %d/%d 个结果。请缩小搜索范围以查找其他会话。",
		LangTraditionalChinese: "顯示 %d/%d 個結果。請縮小搜尋範圍以尋找其他會話。",
		LangJapanese:           "%d/%d 件を表示。検索語を絞り込むと他のセッションを探せます。",
		LangSpanish:            "Se muestran %d de %d resultados. Afina la búsqueda para encontrar otras sesiones.",
	},
	MsgSearchHint: {
		LangRussian:            "Используйте /switch <id>, чтобы переключиться на сессию.",
		LangEnglish:            "Use /switch <id> to switch to a session.",
		LangChinese:            "使用 /switch <id> 切换到对应会话。",
		LangTraditionalChinese: "使用 /switch <id> 切換到對應會話。",
		LangJapanese:           "/switch <id> でセッションを切り替え。",
		LangSpanish:            "Usa /switch <id> para cambiar a una sesión.",
	},
	// Builtin command descriptions
	MsgBuiltinCmdNew: {
		LangRussian:            "Начать новую сессию, аргумент: [name]",
		LangEnglish:            "Start a new session, arg: [name]",
		LangChinese:            "创建新会话，参数: [名称]",
		LangTraditionalChinese: "建立新會話，參數: [名稱]",
		LangJapanese:           "新しいセッションを開始、引数: [名前]",
		LangSpanish:            "Iniciar una nueva sesión, arg: [nombre]",
	},
	MsgBuiltinCmdList: {
		LangRussian:            "Список сессий агента",
		LangEnglish:            "List agent sessions",
		LangChinese:            "列出 Agent 会话列表",
		LangTraditionalChinese: "列出 Agent 會話列表",
		LangJapanese:           "エージェントセッション一覧",
		LangSpanish:            "Listar sesiones del agente",
	},
	MsgBuiltinCmdSearch: {
		LangRussian:            "Поиск по именам, ID и сохранённой истории сессий, аргумент: <keyword>",
		LangEnglish:            "Search session names, IDs and saved history, arg: <keyword>",
		LangChinese:            "搜索会话名称、ID 和已保存历史，参数: <关键词>",
		LangTraditionalChinese: "搜尋會話名稱、ID 和已儲存歷史，參數: <關鍵詞>",
		LangJapanese:           "セッション名・ID・保存済み履歴で検索、引数: <キーワード>",
		LangSpanish:            "Buscar nombres, IDs e historial guardado, arg: <palabra_clave>",
	},
	MsgBuiltinCmdSwitch: {
		LangRussian:            "Возобновить сессию по номеру в списке, аргумент: <number>",
		LangEnglish:            "Resume a session by its list number, arg: <number>",
		LangChinese:            "按列表序号切换会话，参数: <序号>",
		LangTraditionalChinese: "按列表序號切換會話，參數: <序號>",
		LangJapanese:           "リスト番号でセッションを切り替え、引数: <番号>",
		LangSpanish:            "Reanudar sesión por su número en la lista, arg: <número>",
	},
	MsgBuiltinCmdDelete: {
		LangRussian:            "Удалить сессии по номерам в списке, аргументы: <number> | 1,2,3 | 3-7 | 1,3-5,8",
		LangEnglish:            "Delete session(s) by list number, args: <number> | 1,2,3 | 3-7 | 1,3-5,8",
		LangChinese:            "按列表序号删除会话，参数: <序号> | 1,2,3 | 3-7 | 1,3-5,8",
		LangTraditionalChinese: "按列表序號刪除會話，參數: <序號> | 1,2,3 | 3-7 | 1,3-5,8",
		LangJapanese:           "リスト番号でセッションを削除、引数: <番号> | 1,2,3 | 3-7 | 1,3-5,8",
		LangSpanish:            "Eliminar sesión(es) por número de lista, args: <número> | 1,2,3 | 3-7 | 1,3-5,8",
	},
	MsgBuiltinCmdName: {
		LangRussian:            "Назвать сессию для удобства поиска, аргументы: [number] <text>",
		LangEnglish:            "Name a session for easy identification, arg: [number] <text>",
		LangChinese:            "给会话命名，方便识别，参数: [序号] <名称>",
		LangTraditionalChinese: "為會話命名，方便辨識，參數: [序號] <名稱>",
		LangJapanese:           "セッションに名前を付ける、引数: [番号] <名前>",
		LangSpanish:            "Nombrar una sesión para fácil identificación, arg: [número] <texto>",
	},
	MsgBuiltinCmdCurrent: {
		LangRussian:            "Показать текущую активную сессию",
		LangEnglish:            "Show current active session",
		LangChinese:            "查看当前活跃会话",
		LangTraditionalChinese: "查看當前活躍會話",
		LangJapanese:           "現在のアクティブセッションを表示",
		LangSpanish:            "Mostrar sesión activa actual",
	},
	MsgBuiltinCmdHistory: {
		LangRussian:            "Последние n сообщений, аргумент: [n] (по умолчанию 10)",
		LangEnglish:            "Show last n messages, arg: [n] (default 10)",
		LangChinese:            "查看最近 n 条消息，参数: [n]（默认 10）",
		LangTraditionalChinese: "查看最近 n 條訊息，參數: [n]（預設 10）",
		LangJapanese:           "直近 n 件のメッセージを表示、引数: [n]（デフォルト 10）",
		LangSpanish:            "Mostrar últimos n mensajes, arg: [n] (por defecto 10)",
	},
	MsgBuiltinCmdProvider: {
		LangRussian:            "Управление провайдерами API, аргумент: [list|add|remove|switch|clear]",
		LangEnglish:            "Manage API providers, arg: [list|add|remove|switch|clear]",
		LangChinese:            "管理 API Provider，参数: [list|add|remove|switch|clear]",
		LangTraditionalChinese: "管理 API Provider，參數: [list|add|remove|switch|clear]",
		LangJapanese:           "API プロバイダ管理、引数: [list|add|remove|switch|clear]",
		LangSpanish:            "Gestionar proveedores API, arg: [list|add|remove|switch|clear]",
	},
	MsgBuiltinCmdMemory: {
		LangRussian:            "Просмотр и изменение файлов памяти агента, аргумент: [add|global|global add]",
		LangEnglish:            "View/edit agent memory files, arg: [add|global|global add]",
		LangChinese:            "查看/编辑 Agent 记忆文件，参数: [add|global|global add]",
		LangTraditionalChinese: "查看/編輯 Agent 記憶檔案，參數: [add|global|global add]",
		LangJapanese:           "エージェントメモリの表示/編集、引数: [add|global|global add]",
		LangSpanish:            "Ver/editar archivos de memoria del agente, arg: [add|global|global add]",
	},
	MsgBuiltinCmdAllow: {
		LangRussian:            "Заранее разрешить инструмент (со следующей сессии), аргумент: <tool>",
		LangEnglish:            "Pre-allow a tool (next session), arg: <tool>",
		LangChinese:            "预授权工具（下次会话生效），参数: <工具名>",
		LangTraditionalChinese: "預授權工具（下次會話生效），參數: <工具名>",
		LangJapanese:           "ツールを事前許可（次のセッションで有効）、引数: <ツール>",
		LangSpanish:            "Pre-autorizar herramienta (próxima sesión), arg: <herramienta>",
	},
	MsgBuiltinCmdModel: {
		LangRussian:            "Просмотр и смена модели, аргумент: [name]",
		LangEnglish:            "View/switch model, arg: [name]",
		LangChinese:            "查看/切换模型，参数: [名称]",
		LangTraditionalChinese: "查看/切換模型，參數: [名稱]",
		LangJapanese:           "モデルの表示/切り替え、引数: [名前]",
		LangSpanish:            "Ver/cambiar modelo, arg: [nombre]",
	},
	MsgBuiltinCmdReasoning: {
		LangRussian:            "Просмотр и смена уровня рассуждений, аргумент: [level]",
		LangEnglish:            "View/switch reasoning effort, arg: [level]",
		LangChinese:            "查看/切换推理强度，参数: [等级]",
		LangTraditionalChinese: "查看/切換推理強度，參數: [等級]",
		LangJapanese:           "推論強度の表示/切り替え、引数: [レベル]",
		LangSpanish:            "Ver/cambiar esfuerzo de razonamiento, arg: [nivel]",
	},
	MsgBuiltinCmdMode: {
		LangRussian:            "Просмотр и смена режима разрешений, аргумент: [name]",
		LangEnglish:            "View/switch permission mode, arg: [name]",
		LangChinese:            "查看/切换权限模式，参数: [名称]",
		LangTraditionalChinese: "查看/切換權限模式，參數: [名稱]",
		LangJapanese:           "権限モードの表示/切り替え、引数: [名前]",
		LangSpanish:            "Ver/cambiar modo de permisos, arg: [nombre]",
	},
	MsgBuiltinCmdLang: {
		LangRussian:            "Просмотр и смена языка, аргумент: [en|zh|zh-TW|ja|es|ru|auto]",
		LangEnglish:            "View/switch language, arg: [en|zh|zh-TW|ja|es|auto]",
		LangChinese:            "查看/切换语言，参数: [en|zh|zh-TW|ja|es|auto]",
		LangTraditionalChinese: "查看/切換語言，參數: [en|zh|zh-TW|ja|es|auto]",
		LangJapanese:           "言語の表示/切り替え、引数: [en|zh|zh-TW|ja|es|auto]",
		LangSpanish:            "Ver/cambiar idioma, arg: [en|zh|zh-TW|ja|es|auto]",
	},
	MsgBuiltinCmdQuiet: {
		LangRussian:            "Показать/скрыть рассуждения и ход работы инструментов, аргумент: [global]",
		LangEnglish:            "Toggle thinking/tool progress, arg: [global]",
		LangChinese:            "开关思考和工具进度消息, 参数: [global]",
		LangTraditionalChinese: "開關思考和工具進度訊息, 參數: [global]",
		LangJapanese:           "思考/ツール進捗メッセージの表示切替, 引数: [global]",
		LangSpanish:            "Alternar mensajes de progreso, arg: [global]",
	},
	MsgBuiltinCmdGoal: {
		LangEnglish:            "Manage native goals: set/edit/show/pause/resume/clear/budget",
		LangChinese:            "管理原生 Goal：设置/编辑/查看/暂停/恢复/清除/预算",
		LangTraditionalChinese: "管理原生 Goal：設定/編輯/查看/暫停/恢復/清除/預算",
		LangJapanese:           "ネイティブ Goal の設定・編集・表示・停止・再開・削除・予算",
		LangSpanish:            "Gestionar objetivos nativos: crear/editar/ver/pausar/reanudar/eliminar/presupuesto",
	},
	MsgBuiltinCmdCompress: {
		LangRussian:            "Сжать контекст беседы",
		LangEnglish:            "Compress conversation context",
		LangChinese:            "压缩会话上下文",
		LangTraditionalChinese: "壓縮會話上下文",
		LangJapanese:           "会話コンテキストを圧縮",
		LangSpanish:            "Comprimir contexto de conversación",
	},
	MsgBuiltinCmdRetry: {
		LangEnglish:            "Retry or replace the latest user message, arg: [new text]",
		LangChinese:            "撤回并重试上一条用户消息，参数：[新内容]",
		LangTraditionalChinese: "撤回並重試上一條使用者訊息，參數：[新內容]",
		LangJapanese:           "直前のユーザーメッセージを再試行・置換、引数: [新しい内容]",
		LangSpanish:            "Reintentar o reemplazar el último mensaje, arg: [texto nuevo]",
	},
	MsgBuiltinCmdStop: {
		LangRussian:            "Остановить выполнение",
		LangEnglish:            "Stop current execution",
		LangChinese:            "停止当前执行",
		LangTraditionalChinese: "停止當前執行",
		LangJapanese:           "現在の実行を停止",
		LangSpanish:            "Detener ejecución actual",
	},
	MsgBuiltinCmdBg: {
		LangEnglish:            "Keep the current task running in the background and start a new conversation",
		LangChinese:            "让当前任务在后台继续运行，并开启新会话",
		LangTraditionalChinese: "讓目前的任務在背景繼續執行，並開啟新會話",
		LangJapanese:           "現在のタスクをバックグラウンドで続行し、新しい会話を開始",
		LangSpanish:            "Mantén la tarea en segundo plano y comienza una conversación nueva",
	},
	MsgBuiltinCmdFg: {
		LangEnglish:            "Choose a background conversation or return with /fg <n>",
		LangChinese:            "选择后台会话，或用 /fg <序号> 切回",
		LangTraditionalChinese: "選擇背景會話，或用 /fg <序號> 切回",
		LangJapanese:           "会話を選択するか /fg <番号> で戻る",
		LangSpanish:            "Elige una conversación o vuelve con /fg <n>",
	},
	MsgBuiltinCmdCron: {
		LangRussian:            "Управление задачами по расписанию, аргумент: [add|list|exec|del|enable|disable]",
		LangEnglish:            "Manage scheduled tasks, arg: [add|list|exec|del|enable|disable]",
		LangChinese:            "管理定时任务，参数: [add|list|exec|del|enable|disable]",
		LangTraditionalChinese: "管理定時任務，參數: [add|list|exec|del|enable|disable]",
		LangJapanese:           "スケジュールタスク管理、引数: [add|list|exec|del|enable|disable]",
		LangSpanish:            "Gestionar tareas programadas, arg: [add|list|exec|del|enable|disable]",
	},
	MsgBuiltinCmdCommands: {
		LangRussian:            "Управление пользовательскими командами, аргумент: [add|del]",
		LangEnglish:            "Manage custom slash commands, arg: [add|del]",
		LangChinese:            "管理自定义命令，参数: [add|del]",
		LangTraditionalChinese: "管理自訂命令，參數: [add|del]",
		LangJapanese:           "カスタムコマンド管理、引数: [add|del]",
		LangSpanish:            "Gestionar comandos personalizados, arg: [add|del]",
	},
	MsgBuiltinCmdAlias: {
		LangRussian:            "Управление псевдонимами команд, аргумент: [add|del]",
		LangEnglish:            "Manage command aliases, arg: [add|del]",
		LangChinese:            "管理命令别名，参数: [add|del]",
		LangTraditionalChinese: "管理命令別名，參數: [add|del]",
		LangJapanese:           "コマンドエイリアス管理、引数: [add|del]",
		LangSpanish:            "Gestionar alias de comandos, arg: [add|del]",
	},
	MsgBuiltinCmdSkills: {
		LangRussian:            "Список навыков агента (из SKILL.md)",
		LangEnglish:            "List agent skills (from SKILL.md)",
		LangChinese:            "列出 Agent Skills（来自 SKILL.md）",
		LangTraditionalChinese: "列出 Agent Skills（來自 SKILL.md）",
		LangJapanese:           "エージェントスキル一覧（SKILL.md から）",
		LangSpanish:            "Listar skills del agente (desde SKILL.md)",
	},
	MsgBuiltinCmdConfig: {
		LangRussian:            "Просмотр и изменение настроек во время работы, аргументы: [get|set|reload] [key] [value]",
		LangEnglish:            "View/update runtime configuration, arg: [get|set|reload] [key] [value]",
		LangChinese:            "查看/修改运行时配置，参数: [get|set|reload] [键] [值]",
		LangTraditionalChinese: "查看/修改執行階段配置，參數: [get|set|reload] [鍵] [值]",
		LangJapanese:           "ランタイム設定の表示/変更、引数: [get|set|reload] [キー] [値]",
		LangSpanish:            "Ver/actualizar configuración en tiempo de ejecución, arg: [get|set|reload] [clave] [valor]",
	},
	MsgBuiltinCmdDoctor: {
		LangRussian:            "Запустить диагностику системы",
		LangEnglish:            "Run system diagnostics",
		LangChinese:            "运行系统诊断",
		LangTraditionalChinese: "執行系統診斷",
		LangJapanese:           "システム診断を実行",
		LangSpanish:            "Ejecutar diagnósticos del sistema",
	},
	MsgBuiltinCmdUpgrade: {
		LangRussian:            "Проверить обновления и обновить программу",
		LangEnglish:            "Check for updates and self-update",
		LangChinese:            "检查更新并自动升级",
		LangTraditionalChinese: "檢查更新並自動升級",
		LangJapanese:           "アップデートを確認して自動更新",
		LangSpanish:            "Buscar actualizaciones y auto-actualizar",
	},
	MsgBuiltinCmdRestart: {
		LangRussian:            "Перезапустить службу cc-connect",
		LangEnglish:            "Restart cc-connect service",
		LangChinese:            "重启 cc-connect 服务",
		LangTraditionalChinese: "重啟 cc-connect 服務",
		LangJapanese:           "cc-connect サービスを再起動",
		LangSpanish:            "Reiniciar el servicio cc-connect",
	},
	MsgBuiltinCmdStatus: {
		LangRussian:            "Показать состояние системы",
		LangEnglish:            "Show system status",
		LangChinese:            "查看系统状态",
		LangTraditionalChinese: "查看系統狀態",
		LangJapanese:           "システム状態を表示",
		LangSpanish:            "Mostrar estado del sistema",
	},
	MsgBuiltinCmdUsage: {
		LangRussian:            "Показать использование квот аккаунта и модели",
		LangEnglish:            "Show account/model quota usage",
		LangChinese:            "查看账号/模型限额使用情况",
		LangTraditionalChinese: "查看帳號/模型限額使用情況",
		LangJapanese:           "アカウント/モデル使用量を表示",
		LangSpanish:            "Mostrar uso de cuota de cuenta/modelo",
	},
	MsgBuiltinCmdVersion: {
		LangRussian:            "Показать версию cc-connect",
		LangEnglish:            "Show cc-connect version",
		LangChinese:            "查看 cc-connect 版本",
		LangTraditionalChinese: "查看 cc-connect 版本",
		LangJapanese:           "cc-connect のバージョンを表示",
		LangSpanish:            "Mostrar versión de cc-connect",
	},
	MsgBuiltinCmdHelp: {
		LangRussian:            "Показать эту справку",
		LangEnglish:            "Show this help",
		LangChinese:            "显示此帮助",
		LangTraditionalChinese: "顯示此說明",
		LangJapanese:           "このヘルプを表示",
		LangSpanish:            "Mostrar esta ayuda",
	},
	MsgBuiltinCmdBind: {
		LangRussian:            "Связать текущую сессию с целью, аргумент: <target>",
		LangEnglish:            "Bind current session to a target, arg: <target>",
		LangChinese:            "绑定当前会话到目标，参数: <目标>",
		LangTraditionalChinese: "綁定當前會話到目標，參數: <目標>",
		LangJapanese:           "現在のセッションをターゲットにバインド、引数: <ターゲット>",
		LangSpanish:            "Vincular sesión actual a un objetivo, arg: <objetivo>",
	},
	MsgBuiltinCmdShell: {
		LangRussian:            "Выполнить команду оболочки, аргумент: <command>",
		LangEnglish:            "Run a shell command, arg: <command>",
		LangChinese:            "执行 Shell 命令，参数: <命令>",
		LangTraditionalChinese: "執行 Shell 命令，參數: <命令>",
		LangJapanese:           "シェルコマンドを実行、引数: <コマンド>",
		LangSpanish:            "Ejecutar un comando shell, arg: <comando>",
	},
	MsgBuiltinCmdDir: {
		LangRussian:            "Просмотр, смена или сброс рабочего каталога агента, аргумент: <path>",
		LangEnglish:            "Show, switch, or reset agent working directory, arg: <path>",
		LangChinese:            "查看、切换或重置 Agent 工作目录，参数: <路径>",
		LangTraditionalChinese: "查看、切換或重置 Agent 工作目錄，參數: <路徑>",
		LangJapanese:           "エージェントの作業ディレクトリを表示/変更/リセット、引数: <パス>",
		LangSpanish:            "Ver, cambiar o restablecer el directorio de trabajo del agente, arg: <ruta>",
	},
	MsgBuiltinCmdDiff: {
		LangRussian:            "Сформировать git diff в файле HTML, аргумент: [target]",
		LangEnglish:            "Generate git diff as HTML file, arg: [target]",
		LangChinese:            "生成 git diff 并以 HTML 文件发送，参数: [目标]",
		LangTraditionalChinese: "產生 git diff 並以 HTML 檔案傳送，參數: [目標]",
		LangJapanese:           "git diff を HTML ファイルで生成、引数: [ターゲット]",
		LangSpanish:            "Generar git diff como archivo HTML, arg: [objetivo]",
	},
	MsgBuiltinCmdPs: {
		LangRussian:            "Отправить дополнение к выполняемой задаче",
		LangEnglish:            "Send a P.S. to the running task",
		LangChinese:            "向正在执行的任务追加补充信息",
		LangTraditionalChinese: "向正在執行的任務追加補充資訊",
		LangJapanese:           "実行中のタスクに補足情報を送信",
		LangSpanish:            "Enviar un P.S. a la tarea en curso",
	},
	MsgDiffEmpty: {
		LangRussian:            "Различий нет — рабочее дерево чистое (или нет изменений относительно `%s`).",
		LangEnglish:            "No diff — clean working tree (or no changes vs `%s`).",
		LangChinese:            "无差异 — 工作区干净（或与 `%s` 无变化）。",
		LangTraditionalChinese: "無差異 — 工作區乾淨（或與 `%s` 無變化）。",
		LangJapanese:           "差分なし — 作業ツリーはクリーン（または `%s` との差分なし）。",
		LangSpanish:            "Sin diferencias — árbol limpio (o sin cambios vs `%s`).",
	},
	MsgDiffNoDiff2HTML: {
		LangRussian:            "`diff2html` не установлен, отправляю diff обычным текстом.\nУстановка: `npm install -g diff2html-cli`",
		LangEnglish:            "`diff2html` is not installed, sending plain text diff.\nInstall: `npm install -g diff2html-cli`",
		LangChinese:            "未安装 `diff2html`，将以纯文本发送差异。\n安装命令: `npm install -g diff2html-cli`",
		LangTraditionalChinese: "未安裝 `diff2html`，將以純文字傳送差異。\n安裝指令: `npm install -g diff2html-cli`",
		LangJapanese:           "`diff2html` がインストールされていません。プレーンテキストで差分を送信します。\nインストール: `npm install -g diff2html-cli`",
		LangSpanish:            "`diff2html` no está instalado, enviando diff en texto plano.\nInstalar: `npm install -g diff2html-cli`",
	},
	MsgDirChanged: {
		LangRussian:            "✅ Рабочий каталог изменён на: `%s`\nСледующая сессия запустится в этом каталоге.",
		LangEnglish:            "✅ Work directory changed to: `%s`\nThe next session will start in this directory.",
		LangChinese:            "✅ 工作目录已切换为: `%s`\n下次会话将在此目录下启动。",
		LangTraditionalChinese: "✅ 工作目錄已切換為: `%s`\n下次會話將在此目錄下啟動。",
		LangJapanese:           "✅ 作業ディレクトリを変更しました: `%s`\n次のセッションはこのディレクトリで起動します。",
		LangSpanish:            "✅ Directorio de trabajo cambiado a: `%s`\nLa próxima sesión iniciará en este directorio.",
	},
	MsgDirCurrent: {
		LangRussian:            "📂 Текущий рабочий каталог: `%s`",
		LangEnglish:            "📂 Current work directory: `%s`",
		LangChinese:            "📂 当前工作目录: `%s`",
		LangTraditionalChinese: "📂 當前工作目錄: `%s`",
		LangJapanese:           "📂 現在の作業ディレクトリ: `%s`",
		LangSpanish:            "📂 Directorio de trabajo actual: `%s`",
	},
	MsgDirReset: {
		LangRussian:            "✅ Рабочий каталог сброшен на заданный в настройках: `%s`",
		LangEnglish:            "✅ Work directory reset to the configured default: `%s`",
		LangChinese:            "✅ 工作目录已重置为配置的默认目录: `%s`",
		LangTraditionalChinese: "✅ 工作目錄已重置為設定的預設目錄: `%s`",
		LangJapanese:           "✅ 作業ディレクトリを設定済みのデフォルトに戻しました: `%s`",
		LangSpanish:            "✅ El directorio de trabajo se restauró al valor predeterminado configurado: `%s`",
	},
	MsgDirUsage: {
		LangRussian:            "Использование: `/dir <path>`\n       `/dir reset`\nПример: `/dir ../project`",
		LangEnglish:            "Usage: `/dir <path>`\n       `/dir reset`\nExample: `/dir ../project`",
		LangChinese:            "用法: `/dir <路径>`\n      `/dir reset`\n示例: `/dir ../project`",
		LangTraditionalChinese: "用法: `/dir <路徑>`\n      `/dir reset`\n範例: `/dir ../project`",
		LangJapanese:           "使い方: `/dir <パス>`\n       `/dir reset`\n例: `/dir ../project`",
		LangSpanish:            "Uso: `/dir <ruta>`\n      `/dir reset`\nEjemplo: `/dir ../project`",
	},
	MsgDirNotSupported: {
		LangRussian:            "Этот агент не поддерживает смену рабочего каталога во время работы.",
		LangEnglish:            "This agent does not support dynamic work directory switching.",
		LangChinese:            "当前 Agent 不支持动态切换工作目录。",
		LangTraditionalChinese: "當前 Agent 不支援動態切換工作目錄。",
		LangJapanese:           "このエージェントは動的な作業ディレクトリの切り替えをサポートしていません。",
		LangSpanish:            "Este agente no soporta el cambio dinámico de directorio de trabajo.",
	},
	MsgDirInvalidPath: {
		LangRussian:            "❌ Каталог не существует: `%s`",
		LangEnglish:            "❌ Directory does not exist: `%s`",
		LangChinese:            "❌ 目录不存在: `%s`",
		LangTraditionalChinese: "❌ 目錄不存在: `%s`",
		LangJapanese:           "❌ ディレクトリが存在しません: `%s`",
		LangSpanish:            "❌ El directorio no existe: `%s`",
	},
	MsgDirHistoryTitle: {
		LangRussian:            "📋 История:",
		LangEnglish:            "📋 History:",
		LangChinese:            "📋 历史记录:",
		LangTraditionalChinese: "📋 歷史記錄:",
		LangJapanese:           "📋 履歴:",
		LangSpanish:            "📋 Historial:",
	},
	MsgDirHistoryHint: {
		LangRussian:            "💡 Используйте `/dir <number>` для переключения или `/dir -` для возврата к предыдущему каталогу.",
		LangEnglish:            "💡 Use `/dir <number>` to switch, or `/dir -` for previous.",
		LangChinese:            "💡 使用 `/dir <序号>` 切换，或 `/dir -` 返回上一个目录。",
		LangTraditionalChinese: "💡 使用 `/dir <序號>` 切換，或 `/dir -` 返回上一個目錄。",
		LangJapanese:           "💡 `/dir <番号>` で切り替え、`/dir -` で前のディレクトリに戻ります。",
		LangSpanish:            "💡 Usa `/dir <número>` para cambiar, o `/dir -` para el anterior.",
	},
	MsgDirInvalidIndex: {
		LangRussian:            "❌ Недопустимый номер в истории: %d",
		LangEnglish:            "❌ Invalid history index: %d",
		LangChinese:            "❌ 无效的历史序号: %d",
		LangTraditionalChinese: "❌ 無效的歷史序號: %d",
		LangJapanese:           "❌ 無効な履歴番号: %d",
		LangSpanish:            "❌ Índice de historial inválido: %d",
	},
	MsgDirNoHistory: {
		LangRussian:            "❌ История каталогов недоступна.",
		LangEnglish:            "❌ No directory history available.",
		LangChinese:            "❌ 暂无目录历史记录。",
		LangTraditionalChinese: "❌ 暫無目錄歷史記錄。",
		LangJapanese:           "❌ ディレクトリの履歴がありません。",
		LangSpanish:            "❌ No hay historial de directorios.",
	},
	MsgDirNoPrevious: {
		LangRussian:            "❌ В истории нет предыдущего каталога.",
		LangEnglish:            "❌ No previous directory in history.",
		LangChinese:            "❌ 没有上一个目录记录。",
		LangTraditionalChinese: "❌ 沒有上一個目錄記錄。",
		LangJapanese:           "❌ 前のディレクトリが履歴にありません。",
		LangSpanish:            "❌ No hay directorio anterior en el historial.",
	},
	MsgDirCardTitle: {
		LangRussian:            "Рабочий каталог",
		LangEnglish:            "Working directory",
		LangChinese:            "工作目录",
		LangTraditionalChinese: "工作目錄",
		LangJapanese:           "作業ディレクトリ",
		LangSpanish:            "Directorio de trabajo",
	},
	MsgDirCardPageHint: {
		LangRussian:            "Страница %d/%d — используйте `/dir <page>` или кнопки ниже.",
		LangEnglish:            "Page %d/%d — use `/dir <page>` or the buttons below.",
		LangChinese:            "第 %d/%d 页 — 可用 `/dir <页码>` 或下方按钮翻页。",
		LangTraditionalChinese: "第 %d/%d 頁 — 可用 `/dir <頁碼>` 或下方按鈕翻頁。",
		LangJapanese:           "%d/%d ページ — `/dir <ページ>` または下のボタンで移動。",
		LangSpanish:            "Página %d/%d — usa `/dir <página>` o los botones.",
	},
	MsgDirCardEmptyHistory: {
		LangRussian:            "История каталогов пока пуста. Введите `/dir <path>` для переключения или нажмите **Сбросить**, чтобы вернуть каталог по умолчанию.",
		LangEnglish:            "No directory history yet. Type `/dir <path>` to switch, or use **Reset** to restore the default.",
		LangChinese:            "暂无目录历史。可发送 `/dir <路径>` 切换，或点 **重置** 恢复默认目录。",
		LangTraditionalChinese: "暫無目錄歷史。可傳送 `/dir <路徑>` 切換，或點 **重置** 恢復預設目錄。",
		LangJapanese:           "まだディレクトリ履歴がありません。`/dir <パス>` で切替えるか、**リセット** で既定に戻せます。",
		LangSpanish:            "Aún no hay historial de directorios. Usa `/dir <ruta>` o **Restablecer** al valor por defecto.",
	},
	MsgDirCardReset: {
		LangRussian:            "Сбросить",
		LangEnglish:            "Reset",
		LangChinese:            "重置",
		LangTraditionalChinese: "重置",
		LangJapanese:           "リセット",
		LangSpanish:            "Restablecer",
	},
	MsgDirCardPrev: {
		LangRussian:            "Предыдущий",
		LangEnglish:            "Previous",
		LangChinese:            "上一目录",
		LangTraditionalChinese: "上一目錄",
		LangJapanese:           "前へ",
		LangSpanish:            "Anterior",
	},
	MsgShow: {
		LangRussian:            "Показать файл, каталог или фрагмент по ссылке",
		LangEnglish:            "View file / directory / snippet by reference",
		LangChinese:            "按引用查看文件、目录或代码片段",
		LangTraditionalChinese: "按引用查看檔案、目錄或程式碼片段",
		LangJapanese:           "参照からファイル・ディレクトリ・コード断片を表示",
		LangSpanish:            "Ver archivo/directorio/fragmento por referencia",
	},
	MsgShowUsage: {
		LangRussian:            "Использование: `/show <path|path:line|path:start-end|dir/>`\nПример: `/show svc/recovery_session_reconciler.go:12`",
		LangEnglish:            "Usage: `/show <path|path:line|path:start-end|dir/>`\nExample: `/show svc/recovery_session_reconciler.go:12`",
		LangChinese:            "用法: `/show <路径|路径:行号|路径:起止行|目录/>`\n示例: `/show svc/recovery_session_reconciler.go:12`",
		LangTraditionalChinese: "用法: `/show <路徑|路徑:行號|路徑:起止行|目錄/>`\n範例: `/show svc/recovery_session_reconciler.go:12`",
		LangJapanese:           "使い方: `/show <パス|パス:行|パス:開始-終了|dir/>`\n例: `/show svc/recovery_session_reconciler.go:12`",
		LangSpanish:            "Uso: `/show <ruta|ruta:línea|ruta:inicio-fin|dir/>`\nEjemplo: `/show svc/recovery_session_reconciler.go:12`",
	},
	MsgShowParseError: {
		LangRussian:            "❌ Не удалось разобрать ссылку: `%s`",
		LangEnglish:            "❌ Cannot parse reference: `%s`",
		LangChinese:            "❌ 无法解析引用: `%s`",
		LangTraditionalChinese: "❌ 無法解析引用: `%s`",
		LangJapanese:           "❌ 参照を解析できません: `%s`",
		LangSpanish:            "❌ No se puede interpretar la referencia: `%s`",
	},
	MsgShowNotFound: {
		LangRussian:            "❌ Указанный путь не существует: `%s`",
		LangEnglish:            "❌ Referenced path does not exist: `%s`",
		LangChinese:            "❌ 引用路径不存在: `%s`",
		LangTraditionalChinese: "❌ 引用路徑不存在: `%s`",
		LangJapanese:           "❌ 参照パスが存在しません: `%s`",
		LangSpanish:            "❌ La ruta referenciada no existe: `%s`",
	},
	MsgShowDirWithLocation: {
		LangRussian:            "❌ Ссылка на каталог не может содержать номера строк: `%s`",
		LangEnglish:            "❌ Directory references cannot include line information: `%s`",
		LangChinese:            "❌ 目录引用不能带行号信息: `%s`",
		LangTraditionalChinese: "❌ 目錄引用不能帶行號資訊: `%s`",
		LangJapanese:           "❌ ディレクトリ参照に行情報は指定できません: `%s`",
		LangSpanish:            "❌ Una referencia de directorio no puede incluir líneas: `%s`",
	},
	MsgShowReadFailed: {
		LangRussian:            "❌ Не удалось прочитать содержимое по ссылке: %s",
		LangEnglish:            "❌ Failed to read reference: %s",
		LangChinese:            "❌ 读取引用失败: %s",
		LangTraditionalChinese: "❌ 讀取引用失敗: %s",
		LangJapanese:           "❌ 参照の読み取りに失敗しました: %s",
		LangSpanish:            "❌ Error al leer la referencia: %s",
	},

	// Multi-workspace messages
	MsgWsNotEnabled: {
		LangRussian:            "Команды рабочих пространств доступны только в режиме нескольких рабочих пространств.",
		LangEnglish:            "Workspace commands are only available in multi-workspace mode.",
		LangChinese:            "工作区命令仅在多工作区模式下可用。",
		LangTraditionalChinese: "工作區命令僅在多工作區模式下可用。",
		LangJapanese:           "ワークスペースコマンドはマルチワークスペースモードでのみ使用できます。",
		LangSpanish:            "Los comandos de workspace solo están disponibles en modo multi-workspace.",
	},
	MsgWsNoBinding: {
		LangRussian:            "К этому каналу не привязано рабочее пространство.",
		LangEnglish:            "No workspace bound to this channel.",
		LangChinese:            "此频道未绑定工作区。",
		LangTraditionalChinese: "此頻道未綁定工作區。",
		LangJapanese:           "このチャンネルにワークスペースがバインドされていません。",
		LangSpanish:            "No hay workspace vinculado a este canal.",
	},
	MsgRecoveryHint: {
		LangRussian:            "Продолжите задачу: %s",
		LangEnglish:            "Continue your task: %s",
		LangChinese:            "继续任务：%s",
		LangTraditionalChinese: "繼續任務：%s",
		LangJapanese:           "タスクを続ける：%s",
		LangSpanish:            "Continúa tu tarea: %s",
	},
	MsgWsRecentTitle: {
		LangRussian:            "Проекты и рабочие области для %s в этом диалоге",
		LangEnglish:            "Projects / workspaces for %s in this conversation",
		LangChinese:            "%s 在当前聊天中用过的项目 / 工作区",
		LangTraditionalChinese: "%s 在目前聊天中用過的專案 / 工作區",
		LangJapanese:           "この会話で使った %s のプロジェクト / ワークスペース",
		LangSpanish:            "Proyectos / espacios de %s en esta conversación",
	},
	MsgWsRecentHint: {
		LangRussian:            "Выберите рабочую область для просмотра сессий или используйте /workspace switch <id> с ID из списка. ▶ обозначает текущую рабочую область.",
		LangEnglish:            "Select a workspace to browse its sessions. Or use /workspace switch <id> from this list. ▶ marks the current workspace.",
		LangChinese:            "选择工作区查看其中的会话，或使用列表中的 /workspace switch <id>。▶ 表示当前工作区。",
		LangTraditionalChinese: "選擇工作區查看其中的會話，或使用清單中的 /workspace switch <id>。▶ 表示目前工作區。",
		LangJapanese:           "ワークスペースを選んでセッションを表示。または一覧の /workspace switch <id> を使用。▶ は現在地です。",
		LangSpanish:            "Elige un espacio para ver sus sesiones o usa /workspace switch <id> de esta lista. ▶ indica el espacio actual.",
	},
	MsgWsRecentExpired: {
		LangRussian:            "Этой рабочей области больше нет в списке недавних для текущего диалога. Обновите список командой /workspace recent.",
		LangEnglish:            "This workspace is no longer in this conversation's recent list. Use /workspace recent to refresh it.",
		LangChinese:            "此工作区已不在当前聊天的最近列表中。请用 /workspace recent 刷新。",
		LangTraditionalChinese: "此工作區已不在目前聊天的最近清單中。請用 /workspace recent 重新整理。",
		LangJapanese:           "この会話の最近の一覧にないワークスペースです。/workspace recent で更新してください。",
		LangSpanish:            "Este espacio ya no está en la lista reciente de esta conversación. Actualiza con /workspace recent.",
	},
	MsgWsInfo: {
		LangRussian:            "Рабочее пространство: `%s`\nДата привязки: %s",
		LangEnglish:            "Workspace: `%s`\nBound: %s",
		LangChinese:            "工作区: `%s`\n绑定时间: %s",
		LangTraditionalChinese: "工作區: `%s`\n綁定時間: %s",
		LangJapanese:           "ワークスペース: `%s`\nバインド: %s",
		LangSpanish:            "Workspace: `%s`\nVinculado: %s",
	},
	MsgWsInfoShared: {
		LangRussian:            "Рабочее пространство: `%s`\nДата привязки: %s\nИсточник: общее пространство",
		LangEnglish:            "Workspace: `%s`\nBound: %s\nSource: shared",
		LangChinese:            "工作区: `%s`\n绑定时间: %s\n来源: shared",
		LangTraditionalChinese: "工作區: `%s`\n綁定時間: %s\n來源: shared",
		LangJapanese:           "ワークスペース: `%s`\nバインド: %s\nソース: shared",
		LangSpanish:            "Workspace: `%s`\nVinculado: %s\nOrigen: shared",
	},
	MsgWsUsage: {
		LangRussian:            "Использование: `/workspace [bind <name> | route <absolute-path> | init <url> | unbind | list | recent | switch <id> | shared ...]`",
		LangEnglish:            "Usage: `/workspace [bind <name> | route <absolute-path> | init <url> | unbind | list | recent | switch <id> | shared ...]`",
		LangChinese:            "用法: `/workspace [bind <名称> | route <绝对路径> | init <仓库地址> | unbind | list | recent | switch <id> | shared ...]`",
		LangTraditionalChinese: "用法: `/workspace [bind <名稱> | route <絕對路徑> | init <倉庫地址> | unbind | list | recent | switch <id> | shared ...]`",
		LangJapanese:           "使い方: `/workspace [bind <名前> | route <絶対パス> | init <url> | unbind | list | recent | switch <id> | shared ...]`",
		LangSpanish:            "Uso: `/workspace [bind <nombre> | route <ruta-absoluta> | init <url> | unbind | list | recent | switch <id> | shared ...]`",
	},
	MsgWsInitUsage: {
		LangRussian:            "Использование: `/workspace init <git-url or directory-path>`",
		LangEnglish:            "Usage: `/workspace init <git-url or directory-path>`",
		LangChinese:            "用法: `/workspace init <git仓库地址或目录路径>`",
		LangTraditionalChinese: "用法: `/workspace init <git倉庫地址或目錄路徑>`",
		LangJapanese:           "使い方: `/workspace init <git-urlまたはディレクトリパス>`",
		LangSpanish:            "Uso: `/workspace init <git-url o ruta-de-directorio>`",
	},
	MsgWsBindUsage: {
		LangRussian:            "Использование: `/workspace bind <workspace-name>`",
		LangEnglish:            "Usage: `/workspace bind <workspace-name>`",
		LangChinese:            "用法: `/workspace bind <工作区名称>`",
		LangTraditionalChinese: "用法: `/workspace bind <工作區名稱>`",
		LangJapanese:           "使い方: `/workspace bind <ワークスペース名>`",
		LangSpanish:            "Uso: `/workspace bind <nombre-workspace>`",
	},
	MsgWsBindSuccess: {
		LangRussian:            "✅ Рабочее пространство привязано: `%s`",
		LangEnglish:            "✅ Workspace bound: `%s`",
		LangChinese:            "✅ 工作区绑定成功: `%s`",
		LangTraditionalChinese: "✅ 工作區綁定成功: `%s`",
		LangJapanese:           "✅ ワークスペースをバインドしました: `%s`",
		LangSpanish:            "✅ Workspace vinculado: `%s`",
	},
	MsgWsBindNotFound: {
		LangRussian:            "Рабочее пространство не найдено: `%s`",
		LangEnglish:            "Workspace not found: `%s`",
		LangChinese:            "工作区不存在: `%s`",
		LangTraditionalChinese: "工作區不存在: `%s`",
		LangJapanese:           "ワークスペースが見つかりません: `%s`",
		LangSpanish:            "Workspace no encontrado: `%s`",
	},
	MsgWsRouteUsage: {
		LangRussian:            "Использование: `/workspace route <absolute-path>`",
		LangEnglish:            "Usage: `/workspace route <absolute-path>`",
		LangChinese:            "用法: `/workspace route <绝对路径>`",
		LangTraditionalChinese: "用法: `/workspace route <絕對路徑>`",
		LangJapanese:           "使い方: `/workspace route <絶対パス>`",
		LangSpanish:            "Uso: `/workspace route <ruta-absoluta>`",
	},
	MsgWsRouteSuccess: {
		LangRussian:            "✅ Для рабочего пространства задан путь: `%s`",
		LangEnglish:            "✅ Workspace routed: `%s`",
		LangChinese:            "✅ 工作区路由成功: `%s`",
		LangTraditionalChinese: "✅ 工作區路由成功: `%s`",
		LangJapanese:           "✅ ワークスペースをルーティングしました: `%s`",
		LangSpanish:            "✅ Workspace enrutado: `%s`",
	},
	MsgWsRouteAbsoluteRequired: {
		LangRussian:            "Для маршрута рабочего пространства нужен абсолютный путь: `%s`",
		LangEnglish:            "Workspace route must use an absolute path: `%s`",
		LangChinese:            "工作区路由必须使用绝对路径: `%s`",
		LangTraditionalChinese: "工作區路由必須使用絕對路徑: `%s`",
		LangJapanese:           "ワークスペースの route には絶対パスが必要です: `%s`",
		LangSpanish:            "La ruta del workspace debe ser absoluta: `%s`",
	},
	MsgWsRouteNotFound: {
		LangRussian:            "Путь рабочего пространства не найден: `%s`",
		LangEnglish:            "Workspace path not found: `%s`",
		LangChinese:            "工作区路径不存在: `%s`",
		LangTraditionalChinese: "工作區路徑不存在: `%s`",
		LangJapanese:           "ワークスペースのパスが見つかりません: `%s`",
		LangSpanish:            "Ruta de workspace no encontrada: `%s`",
	},
	MsgWsRouteNotDirectory: {
		LangRussian:            "Цель маршрута рабочего пространства не является каталогом: `%s`",
		LangEnglish:            "Workspace route target is not a directory: `%s`",
		LangChinese:            "工作区路由目标不是目录: `%s`",
		LangTraditionalChinese: "工作區路由目標不是目錄: `%s`",
		LangJapanese:           "ワークスペースの route 先がディレクトリではありません: `%s`",
		LangSpanish:            "El destino de workspace route no es un directorio: `%s`",
	},
	MsgWsUnbindSuccess: {
		LangRussian:            "✅ Привязка рабочего пространства удалена.",
		LangEnglish:            "✅ Workspace unbound.",
		LangChinese:            "✅ 已解除工作区绑定。",
		LangTraditionalChinese: "✅ 已解除工作區綁定。",
		LangJapanese:           "✅ ワークスペースのバインドを解除しました。",
		LangSpanish:            "✅ Workspace desvinculado.",
	},
	MsgWsListEmpty: {
		LangRussian:            "Нет привязанных рабочих пространств.",
		LangEnglish:            "No workspaces bound.",
		LangChinese:            "没有绑定的工作区。",
		LangTraditionalChinese: "沒有綁定的工作區。",
		LangJapanese:           "バインドされたワークスペースがありません。",
		LangSpanish:            "No hay workspaces vinculados.",
	},
	MsgWsListTitle: {
		LangRussian:            "Привязанные рабочие пространства:",
		LangEnglish:            "Bound workspaces:",
		LangChinese:            "已绑定的工作区：",
		LangTraditionalChinese: "已綁定的工作區：",
		LangJapanese:           "バインドされたワークスペース：",
		LangSpanish:            "Workspaces vinculados:",
	},
	MsgWsSharedNoBinding: {
		LangRussian:            "К этому каналу не привязано общее рабочее пространство.",
		LangEnglish:            "No shared workspace bound to this channel.",
		LangChinese:            "此频道未绑定共享工作区。",
		LangTraditionalChinese: "此頻道未綁定共享工作區。",
		LangJapanese:           "このチャンネルに共有ワークスペースがバインドされていません。",
		LangSpanish:            "No hay workspace compartido vinculado a este canal.",
	},
	MsgWsSharedUsage: {
		LangRussian:            "Использование: `/workspace shared [bind <name> | route <absolute-path> | init <url> | unbind | list]`",
		LangEnglish:            "Usage: `/workspace shared [bind <name> | route <absolute-path> | init <url> | unbind | list]`",
		LangChinese:            "用法: `/workspace shared [bind <名称> | route <绝对路径> | init <仓库地址> | unbind | list]`",
		LangTraditionalChinese: "用法: `/workspace shared [bind <名稱> | route <絕對路徑> | init <倉庫地址> | unbind | list]`",
		LangJapanese:           "使い方: `/workspace shared [bind <名前> | route <絶対パス> | init <url> | unbind | list]`",
		LangSpanish:            "Uso: `/workspace shared [bind <nombre> | route <ruta-absoluta> | init <url> | unbind | list]`",
	},
	MsgWsSharedBindSuccess: {
		LangRussian:            "✅ Общее рабочее пространство привязано: `%s`",
		LangEnglish:            "✅ Shared workspace bound: `%s`",
		LangChinese:            "✅ 共享工作区绑定成功: `%s`",
		LangTraditionalChinese: "✅ 共享工作區綁定成功: `%s`",
		LangJapanese:           "✅ 共有ワークスペースをバインドしました: `%s`",
		LangSpanish:            "✅ Workspace compartido vinculado: `%s`",
	},
	MsgWsSharedRouteSuccess: {
		LangRussian:            "✅ Для общего рабочего пространства задан путь: `%s`",
		LangEnglish:            "✅ Shared workspace routed: `%s`",
		LangChinese:            "✅ 共享工作区路由成功: `%s`",
		LangTraditionalChinese: "✅ 共享工作區路由成功: `%s`",
		LangJapanese:           "✅ 共有ワークスペースをルーティングしました: `%s`",
		LangSpanish:            "✅ Workspace compartido enrutado: `%s`",
	},
	MsgWsSharedUnbindSuccess: {
		LangRussian:            "✅ Привязка общего рабочего пространства удалена.",
		LangEnglish:            "✅ Shared workspace unbound.",
		LangChinese:            "✅ 已解除共享工作区绑定。",
		LangTraditionalChinese: "✅ 已解除共享工作區綁定。",
		LangJapanese:           "✅ 共有ワークスペースのバインドを解除しました。",
		LangSpanish:            "✅ Workspace compartido desvinculado.",
	},
	MsgWsSharedListEmpty: {
		LangRussian:            "Нет привязанных общих рабочих пространств.",
		LangEnglish:            "No shared workspaces bound.",
		LangChinese:            "没有绑定的共享工作区。",
		LangTraditionalChinese: "沒有綁定的共享工作區。",
		LangJapanese:           "バインドされた共有ワークスペースがありません。",
		LangSpanish:            "No hay workspaces compartidos vinculados.",
	},
	MsgWsSharedListTitle: {
		LangRussian:            "Общие рабочие пространства:",
		LangEnglish:            "Shared workspaces:",
		LangChinese:            "共享工作区：",
		LangTraditionalChinese: "共享工作區：",
		LangJapanese:           "共有ワークスペース：",
		LangSpanish:            "Workspaces compartidos:",
	},
	MsgWsSharedOnlyHint: {
		LangRussian:            "Текущее рабочее пространство задано общей привязкой. Используйте `/workspace shared unbind`, чтобы удалить её.",
		LangEnglish:            "The current effective workspace comes from the shared layer. Use `/workspace shared unbind` to remove it.",
		LangChinese:            "当前生效的工作区来自 shared 层。请使用 `/workspace shared unbind` 解除绑定。",
		LangTraditionalChinese: "當前生效的工作區來自 shared 層。請使用 `/workspace shared unbind` 解除綁定。",
		LangJapanese:           "現在有効なワークスペースは shared レイヤー由来です。解除するには `/workspace shared unbind` を使用してください。",
		LangSpanish:            "El workspace efectivo actual proviene de la capa shared. Usa `/workspace shared unbind` para quitarlo.",
	},
	MsgWsNotFoundHint: {
		LangRussian:            "Для этого канала не найдено рабочее пространство. Отправьте URL Git-репозитория, путь к локальному каталогу или используйте `/workspace init <url-or-path>`.",
		LangEnglish:            "No workspace found for this channel. Send a git repo URL, a local directory path, or use `/workspace init <url-or-path>`.",
		LangChinese:            "此频道未找到工作区。请发送 git 仓库地址或本地目录路径，或使用 `/workspace init <仓库地址或目录路径>`。",
		LangTraditionalChinese: "此頻道未找到工作區。請發送 git 倉庫地址或本地目錄路徑，或使用 `/workspace init <倉庫地址或目錄路徑>`。",
		LangJapanese:           "このチャンネルにワークスペースが見つかりません。git URL またはローカルディレクトリパスを送信するか、`/workspace init <urlまたはパス>` を使用してください。",
		LangSpanish:            "No se encontró workspace para este canal. Envía una URL de repo git, una ruta de directorio local, o usa `/workspace init <url-o-ruta>`.",
	},
	MsgWsNotFoundHintGitOnly: {
		LangRussian:            "Для этого канала не найдено рабочее пространство. Отправьте URL Git-репозитория или используйте `/workspace init <git-url>`.",
		LangEnglish:            "No workspace found for this channel. Send a git repo URL or use `/workspace init <git-url>`.",
		LangChinese:            "此频道未找到工作区。请发送 git 仓库地址，或使用 `/workspace init <git仓库地址>`。",
		LangTraditionalChinese: "此頻道未找到工作區。請發送 git 倉庫地址，或使用 `/workspace init <git倉庫地址>`。",
		LangJapanese:           "このチャンネルにワークスペースが見つかりません。git URL を送信するか、`/workspace init <git-url>` を使用してください。",
		LangSpanish:            "No se encontró workspace para este canal. Envía una URL de repo git o usa `/workspace init <git-url>`.",
	},
	MsgWsResolutionError: {
		LangRussian:            "Ошибка определения рабочего пространства: %v",
		LangEnglish:            "Workspace resolution error: %v",
		LangChinese:            "工作区解析错误: %v",
		LangTraditionalChinese: "工作區解析錯誤: %v",
		LangJapanese:           "ワークスペース解決エラー: %v",
		LangSpanish:            "Error de resolución de workspace: %v",
	},
	MsgWsCloneProgress: {
		LangRussian:            "🔄 Клонирую репозиторий: %s",
		LangEnglish:            "🔄 Cloning repository: %s",
		LangChinese:            "🔄 正在克隆仓库: %s",
		LangTraditionalChinese: "🔄 正在克隆倉庫: %s",
		LangJapanese:           "🔄 リポジトリをクローン中: %s",
		LangSpanish:            "🔄 Clonando repositorio: %s",
	},
	MsgWsCloneSuccess: {
		LangRussian:            "✅ Репозиторий успешно клонирован: `%s`",
		LangEnglish:            "✅ Repository cloned successfully: `%s`",
		LangChinese:            "✅ 仓库克隆成功: `%s`",
		LangTraditionalChinese: "✅ 倉庫克隆成功: `%s`",
		LangJapanese:           "✅ リポジトリのクローンに成功しました: `%s`",
		LangSpanish:            "✅ Repositorio clonado exitosamente: `%s`",
	},
	MsgWsCloneFailed: {
		LangRussian:            "❌ Не удалось клонировать репозиторий: %v",
		LangEnglish:            "❌ Failed to clone repository: %v",
		LangChinese:            "❌ 克隆仓库失败: %v",
		LangTraditionalChinese: "❌ 克隆倉庫失敗: %v",
		LangJapanese:           "❌ リポジトリのクローンに失敗しました: %v",
		LangSpanish:            "❌ Error al clonar repositorio: %v",
	},
	MsgWsInitDirNotFound: {
		LangRussian:            "Каталог не найден: `%s`. Укажите существующий путь к каталогу или URL Git-репозитория.",
		LangEnglish:            "Directory not found: `%s`. Please provide a valid directory path or a git URL.",
		LangChinese:            "目录不存在: `%s`。请提供有效的目录路径或 git 仓库地址。",
		LangTraditionalChinese: "目錄不存在: `%s`。請提供有效的目錄路徑或 git 倉庫地址。",
		LangJapanese:           "ディレクトリが見つかりません: `%s`。有効なディレクトリパスまたは git URL を指定してください。",
		LangSpanish:            "Directorio no encontrado: `%s`. Proporcione una ruta de directorio válida o una URL de git.",
	},
	MsgWsInitInvalidTarget: {
		LangRussian:            "Укажите URL Git-репозитория (например, `https://github.com/org/repo`) или путь к локальному каталогу.",
		LangEnglish:            "Please provide a git URL (e.g. `https://github.com/org/repo`) or a local directory path.",
		LangChinese:            "请提供 git 仓库地址（如 `https://github.com/org/repo`）或本地目录路径。",
		LangTraditionalChinese: "請提供 git 倉庫地址（如 `https://github.com/org/repo`）或本地目錄路徑。",
		LangJapanese:           "git URL（例: `https://github.com/org/repo`）またはローカルディレクトリパスを指定してください。",
		LangSpanish:            "Proporcione una URL de git (ej. `https://github.com/org/repo`) o una ruta de directorio local.",
	},
	MsgWsInitLocalPathsDisabled: {
		LangRussian:            "Локальные каталоги отключены для `/workspace init`. Используйте URL Git-репозитория или включите `workspace_init_allow_local_paths = true` для этого проекта.",
		LangEnglish:            "Local directory targets are disabled for `/workspace init`. Use a git URL, or enable `workspace_init_allow_local_paths = true` for this project.",
		LangChinese:            "`/workspace init` 未启用本地目录目标。请使用 git 仓库地址，或在此项目配置 `workspace_init_allow_local_paths = true`。",
		LangTraditionalChinese: "`/workspace init` 未啟用本機目錄目標。請使用 git 倉庫地址，或在此專案配置 `workspace_init_allow_local_paths = true`。",
		LangJapanese:           "`/workspace init` ではローカルディレクトリ対象が無効です。git URL を使うか、このプロジェクトで `workspace_init_allow_local_paths = true` を有効にしてください。",
		LangSpanish:            "Los destinos de directorio local están deshabilitados para `/workspace init`. Use una URL de git o habilite `workspace_init_allow_local_paths = true` para este proyecto.",
	},
	MsgAgentSendToolPrompt: {
		LangRussian: "### Отправка созданных изображений, файлов и голосовых сообщений пользователю\n" +
			"Если вы создали локальное изображение или файл, который нужно отправить пользователю, используйте:\n" +
			"\n" +
			"  cc-connect send --image /absolute/path/to/image.png\n" +
			"  cc-connect send --file /absolute/path/to/report.pdf\n" +
			"  cc-connect send --file /absolute/path/to/report.pdf --image /absolute/path/to/chart.png\n" +
			"\n" +
			"Флаги --image / --file можно повторять. Используйте эту команду только для созданных вложений, которые нужно доставить пользователю.\n" +
			"Если вы добавляете --message, не повторяйте ту же фразу в обычном ответе: он тоже доставляется автоматически.\n" +
			"\n" +
			"Для отправки аудио (mp3/wav/m4a/ogg/opus) или видео (mp4/mov/webm), которое должно отображаться как голосовое сообщение или встроенный видеоплеер, а не как обычный файл для скачивания, используйте специальные флаги:\n" +
			"\n" +
			"  cc-connect send --audio /absolute/path/to/clip.mp3\n" +
			"  cc-connect send --video /absolute/path/to/demo.mp4\n" +
			"\n" +
			"На поддерживаемых платформах вложения отображаются как встроенные медиа (например, голосовые сообщения Feishu и Telegram). cc-connect автоматически преобразует аудио в предпочтительный кодек платформы (например, opus для Feishu). Если платформа не поддерживает специальную отправку аудио/видео, cc-connect автоматически отправит вложение как файл, чтобы доставка состоялась. НЕ заменяйте запрошенное пользователем аудио или видео отправкой через --file.\n" +
			"\n" +
			"Если пользователь явно просит озвучить текст, используйте:\n" +
			"\n" +
			"  cc-connect send --tts \"текст для озвучивания\"\n" +
			"\n" +
			"После успешного выполнения cc-connect send --tts (или --audio) отвечайте только NO_REPLY, если пользователь не просил также видимого текстового подтверждения. Это предотвращает отправку лишнего текста после голосового сообщения.",
		LangEnglish: `### Send generated images, files, or voice messages back to the user
When you generate a local image or file that should be sent to the user, use:

  cc-connect send --image /absolute/path/to/image.png
  cc-connect send --file /absolute/path/to/report.pdf
  cc-connect send --file /absolute/path/to/report.pdf --image /absolute/path/to/chart.png

You may repeat --image / --file multiple times. Use this only for generated attachments that need to be delivered to the user.
If you include --message, do not repeat the exact same sentence again in your normal reply, because your normal reply is also delivered automatically.

When sending an audio (mp3/wav/m4a/ogg/opus) or video (mp4/mov/webm) clip that should render inline as a native voice bubble or video player — instead of as a generic file download — use the dedicated flags:

  cc-connect send --audio /absolute/path/to/clip.mp3
  cc-connect send --video /absolute/path/to/demo.mp4

These render as native media on platforms that support it (e.g. Feishu voice bubbles, Telegram voice messages). cc-connect transparently transcodes audio to the platform's preferred codec (e.g. opus for Feishu). On platforms without dedicated audio/video support cc-connect automatically falls back to the file-attachment path so delivery is preserved. Do NOT downgrade the user's request to --file when they explicitly asked for audio or video.

When the user explicitly asks you to synthesize speech from text, use:

  cc-connect send --tts "text to speak"

After cc-connect send --tts (or --audio) succeeds, reply only with NO_REPLY unless the user also asked for a visible text confirmation. This prevents sending an extra text message after the voice message.`,
		LangChinese: `### 把生成的图片、文件、语音消息回发给用户
当你生成了需要发送给用户的本地图片或文件时,使用:

  cc-connect send --image /absolute/path/to/image.png
  cc-connect send --file /absolute/path/to/report.pdf
  cc-connect send --file /absolute/path/to/report.pdf --image /absolute/path/to/chart.png

可以重复使用 --image / --file。仅在需要把生成的附件投递到用户时使用这个命令。
如果同时使用了 --message,不要在正常回复里再说一遍完全相同的句子,因为正常回复本身也会自动发送给用户。

发送音频 (mp3/wav/m4a/ogg/opus) 或视频 (mp4/mov/webm) 片段、且希望它们以内联的原生语音气泡或视频播放器形态呈现(而不是作为普通文件下载)时,使用专用参数:

  cc-connect send --audio /absolute/path/to/clip.mp3
  cc-connect send --video /absolute/path/to/demo.mp4

这些参数会在支持原生媒体的平台上渲染为原生形态(例如飞书的语音气泡、Telegram 的语音消息)。cc-connect 会自动把音频转码为平台偏好的编码(例如飞书的 opus)。在不支持专用音视频的平台,cc-connect 会自动回退到文件附件路径以保证投递成功。当用户明确要求 audio/video 时,不要把请求降级为 --file。

当用户明确要求把文字合成为语音时,使用:

  cc-connect send --tts "要朗读的文字"

cc-connect send --tts(或 --audio)成功之后,除非用户同时要求可见的文字确认,否则只回复 NO_REPLY,避免在语音消息后再发一条文字消息。`,
	},
	MsgAgentCronToolPrompt: {
		LangRussian: "### Задачи по расписанию: когда использовать /cron, а когда /timer\n" +
			"\n" +
			"В cc-connect есть ДВЕ разные команды планирования. Неверный выбор запутает пользователя.\n" +
			"\n" +
			"  ┌──────────────────────────────────┬────────────────────────────────────┐\n" +
			"  │ Используйте cc-connect cron …     │ Используйте cc-connect timer …     │\n" +
			"  ├──────────────────────────────────┼────────────────────────────────────┤\n" +
			"  │ Повторяющееся расписание          │ Разовая задержка / разовый запуск  │\n" +
			"  │ «каждый день/неделю/час»           │ «через X минут/часов/завтра»        │\n" +
			"  │ «ежедневно/по понедельникам»       │ «через 30 мин», «завтра в 9 утра»   │\n" +
			"  │ «обзор каждое утро в 6»           │ «проверь нагрузку через 3 минуты»  │\n" +
			"  │ Действует до удаления             │ Архивируется после срабатывания    │\n" +
			"  │ Просмотр через /cron              │ Просмотр через /timer              │\n" +
			"  └──────────────────────────────────┴────────────────────────────────────┘\n" +
			"\n" +
			"Подтверждая создание задачи, укажите команду для её просмотра и управления\n" +
			"(«просмотр через /timer» для разовой задачи, «просмотр через /cron» для повторяющейся).\n" +
			"\n" +
			"### Задачи по расписанию (cron) — ПОВТОРЯЮЩИЕСЯ\n" +
			"Если пользователь просит делать что-то по расписанию (например, «каждое утро в 6 присылай обзор популярных проектов GitHub»), выполните через инструмент Bash:\n" +
			"\n" +
			"  cc-connect cron add --cron \"<min> <hour> <day> <month> <weekday>\" --prompt \"<task description>\" --desc \"<short label>\"\n" +
			"\n" +
			"Переменные окружения CC_PROJECT и CC_SESSION_KEY уже заданы, поэтому указывать --project или --session-key НЕ нужно.\n" +
			"\n" +
			"Необязательные флаги:\n" +
			"  --session-mode <mode>     reuse (по умолчанию) или new-per-run (новая сессия при каждом запуске)\n" +
			"  --timeout-mins <n>        максимальное время ожидания запуска в минутах (по умолчанию 30, 0 = без ограничения)\n" +
			"  --exec <command>          выполнить команду оболочки напрямую вместо --prompt\n" +
			"\n" +
			"Примеры:\n" +
			"  cc-connect cron add --cron \"0 6 * * *\" --prompt \"Собери популярные репозитории GitHub и пришли обзор\" --desc \"Ежедневный обзор GitHub\"\n" +
			"  cc-connect cron add --cron \"0 9 * * 1\" --prompt \"Подготовь еженедельный отчёт о состоянии проекта\" --desc \"Еженедельный отчёт\"\n" +
			"  cc-connect cron add --cron \"*/2 * * * *\" --exec \"ipconfig\" --session-mode new-per-run --desc \"ipconfig каждые 2 минуты\"\n" +
			"\n" +
			"Также можно просматривать, запускать, изменять и удалять задачи cron:\n" +
			"  cc-connect cron list\n" +
			"  cc-connect cron info <job-id> [field]\n" +
			"  cc-connect cron exec <job-id>\n" +
			"  cc-connect cron edit <job-id> <field> <value>\n" +
			"  cc-connect cron del <job-id>\n" +
			"\n" +
			"Перед изменением существующей задачи выполните `cc-connect cron info <job-id>`, чтобы проверить текущие значения. Затем измените через `cron edit` только те поля, о которых попросил пользователь.\n" +
			"Используйте `cron exec <job-id>` для немедленного запуска существующей задачи; это отличается от флага `--exec <command>`, который задаёт команду оболочки при создании задачи cron.\n" +
			"Для изменения одного поля используйте `cron edit`, а не удаление и повторное создание. Не удаляйте и не создавайте задачу заново, если пользователь явно не попросил заменить её.\n" +
			"Основные редактируемые поля:\n" +
			"  cron_expr     новое расписание, например \"0 9 * * *\"\n" +
			"  prompt        новый запрос задачи (или `exec` для команды оболочки)\n" +
			"  description   краткое название\n" +
			"  enabled       true / false  (приостановка без удаления)\n" +
			"  mute          true / false  (отключение всех сообщений)\n" +
			"  timeout_mins  целое число минут (0 = без ограничения)\n" +
			"Полный список полей: `cc-connect cron edit --help`.\n" +
			"\n" +
			"Примеры:\n" +
			"  cc-connect cron exec abc123\n" +
			"  cc-connect cron edit abc123 cron_expr \"0 9 * * *\"\n" +
			"  cc-connect cron edit abc123 enabled false\n" +
			"  cc-connect cron edit abc123 prompt \"Обновлённая задача ежедневного обзора\"",
		LangEnglish: `### Scheduled tasks: when to use /cron vs /timer

cc-connect has TWO distinct scheduling commands. Picking the wrong one creates a confusing UX for the user.

  ┌──────────────────────────────┬─────────────────────────────┐
  │ Use cc-connect cron …        │ Use cc-connect timer …      │
  ├──────────────────────────────┼─────────────────────────────┤
  │ Recurring schedule           │ One-shot delay / one-time   │
  │ "每天/每周/每小时"            │ "X 分钟后/小时后/明天"        │
  │ "every day/week/Monday"      │ "in 30 min", "tomorrow 9am"  │
  │ "每天早上6点总结"             │ "3 分钟后检查负载"            │
  │ Lives forever until deleted  │ Auto-archives after firing  │
  │ Queried via /cron            │ Queried via /timer          │
  └──────────────────────────────┴─────────────────────────────┘

When telling the user the task is scheduled, tell them which command to use to view/manage it
(say "use /timer to view" for one-shot, "use /cron to view" for recurring).

### Scheduled tasks (cron) — RECURRING
When the user asks you to do something on a schedule (e.g. "每天早上6点帮我总结GitHub trending"), use the Bash tool to run:

  cc-connect cron add --cron "<min> <hour> <day> <month> <weekday>" --prompt "<task description>" --desc "<short label>"

Environment variables CC_PROJECT and CC_SESSION_KEY are already set, so you do NOT need to specify --project or --session-key.

Optional flags:
  --session-mode <mode>     reuse (default) or new-per-run (fresh session each trigger)
  --timeout-mins <n>        max wait per run in minutes (default 30, 0 = unlimited)
  --exec <command>          run a shell command directly instead of --prompt

Examples:
  cc-connect cron add --cron "0 6 * * *" --prompt "Collect GitHub trending repos and send a summary" --desc "Daily GitHub Trending"
  cc-connect cron add --cron "0 9 * * 1" --prompt "Generate a weekly project status report" --desc "Weekly Report"
  cc-connect cron add --cron "*/2 * * * *" --exec "ipconfig" --session-mode new-per-run --desc "Every 2 min ipconfig"

You can also list, inspect, run, edit, or delete cron jobs:
  cc-connect cron list
  cc-connect cron info <job-id> [field]
  cc-connect cron exec <job-id>
  cc-connect cron edit <job-id> <field> <value>
  cc-connect cron del <job-id>

When changing an existing job, first run ` + "`cc-connect cron info <job-id>`" + ` to inspect the current values, then use ` + "`cron edit`" + ` for only the field(s) the user asked to change.
Use ` + "`cron exec <job-id>`" + ` to run an existing scheduled task immediately; this is different from the ` + "`--exec <command>`" + ` flag used when creating a shell-command cron job.
Use ` + "`cron edit`" + ` instead of delete-and-recreate when only one field changes. Do not delete and recreate a job unless the user explicitly asks to replace it.
Common editable fields:
  cron_expr     new schedule, e.g. "0 9 * * *"
  prompt        new task prompt (or ` + "`exec`" + ` for shell command)
  description   short label
  enabled       true / false  (pause without deleting)
  mute          true / false  (silence all messages)
  timeout_mins  integer minutes (0 = unlimited)
Run ` + "`cc-connect cron edit --help`" + ` for the full field list.

Examples:
  cc-connect cron exec abc123
  cc-connect cron edit abc123 cron_expr "0 9 * * *"
  cc-connect cron edit abc123 enabled false
  cc-connect cron edit abc123 prompt "Updated daily summary task"`,
		LangChinese: `### 定时任务:什么时候用 /cron,什么时候用 /timer

cc-connect 有两个不同的调度命令。选错会让用户感到很困惑。

  ┌──────────────────────────────┬─────────────────────────────┐
  │ 使用 cc-connect cron …       │ 使用 cc-connect timer …     │
  ├──────────────────────────────┼─────────────────────────────┤
  │ 周期性调度                    │ 单次延时 / 一次性任务         │
  │ "每天/每周/每小时"            │ "X 分钟后/小时后/明天"        │
  │ "every day/week/Monday"      │ "in 30 min", "tomorrow 9am"  │
  │ "每天早上6点总结"             │ "3 分钟后检查负载"            │
  │ 一直存在直到被删除             │ 触发后自动归档                │
  │ 通过 /cron 查看               │ 通过 /timer 查看              │
  └──────────────────────────────┴─────────────────────────────┘

告诉用户任务已安排好后,顺手告诉他们用哪个命令查看/管理:
(单次任务说"用 /timer 查看",周期任务说"用 /cron 查看")。

### 周期任务 (cron) — RECURRING
当用户让你做周期性任务时(例如"每天早上6点帮我总结GitHub trending"),用 Bash 工具执行:

  cc-connect cron add --cron "<分> <时> <日> <月> <星期>" --prompt "<任务描述>" --desc "<简短标签>"

环境变量 CC_PROJECT 和 CC_SESSION_KEY 已经设置好,你不需要传 --project 或 --session-key。

可选参数:
  --session-mode <mode>     reuse(默认)或 new-per-run(每次触发用新会话)
  --timeout-mins <n>        每次运行最长等待分钟数(默认 30,0 = 不限)
  --exec <command>          直接跑 shell 命令而不是 --prompt

示例:
  cc-connect cron add --cron "0 6 * * *" --prompt "汇总 GitHub trending 仓库并发摘要" --desc "每日 GitHub Trending"
  cc-connect cron add --cron "0 9 * * 1" --prompt "生成本周项目状态报告" --desc "每周报告"
  cc-connect cron add --cron "*/2 * * * *" --exec "ipconfig" --session-mode new-per-run --desc "每 2 分钟跑 ipconfig"

你也可以列出、检查、立即执行、修改或删除 cron 任务:
  cc-connect cron list
  cc-connect cron info <job-id> [字段]
  cc-connect cron exec <job-id>
  cc-connect cron edit <job-id> <字段> <新值>
  cc-connect cron del <job-id>

修改现有任务时,先用 ` + "`cc-connect cron info <job-id>`" + ` 看当前值,再用 ` + "`cron edit`" + ` 只改用户要求改的字段。
用 ` + "`cron exec <job-id>`" + ` 立即执行已存在的调度任务;这和创建 shell 任务时用的 ` + "`--exec <command>`" + ` 参数不同。
只有修改一个字段时,用 ` + "`cron edit`" + ` 而不是删除后重建。除非用户明确要求替换任务,不要先删再建。
常用可编辑字段:
  cron_expr     新调度,例如 "0 9 * * *"
  prompt        新任务 prompt(或 ` + "`exec`" + ` 表示 shell 命令)
  description   简短标签
  enabled       true / false(暂停而不删除)
  mute          true / false(静默所有消息)
  timeout_mins  整数分钟(0 = 不限)
完整字段列表见 ` + "`cc-connect cron edit --help`" + `。

示例:
  cc-connect cron exec abc123
  cc-connect cron edit abc123 cron_expr "0 9 * * *"
  cc-connect cron edit abc123 enabled false
  cc-connect cron edit abc123 prompt "更新后的每日摘要任务"`,
	},
	MsgAgentTimerToolPrompt: {
		LangRussian: "### Разовые таймеры (timer) — ОДНОКРАТНЫЙ ОТЛОЖЕННЫЙ ЗАПУСК\n" +
			"Если пользователь просит сделать что-то ЧЕРЕЗ НЕКОТОРОЕ ВРЕМЯ или В КОНКРЕТНЫЙ МОМЕНТ В БУДУЩЕМ\n" +
			"(например, «через два часа проверь PR», «через 3 минуты проверь нагрузку системы», «напомни завтра в 9 утра»),\n" +
			"выполните через инструмент Bash:\n" +
			"\n" +
			"  cc-connect timer add --delay <duration> --prompt \"<task description>\"\n" +
			"\n" +
			"ВАЖНО: НЕ используйте cron для разовых отложенных задач. Выражение cron вида \"4 19 14 6 *\"\n" +
			"означает «каждый год 14 июня в 19:04», а не «один раз в эту дату». В cron нет встроенного\n" +
			"режима однократного запуска — для любых разовых или отложенных запросов используйте timer.\n" +
			"\n" +
			"Примеры длительности: 30m, 2h, 1h30m. Или укажите точное время: --at \"2026-05-16T09:00\"\n" +
			"Точное время без часового пояса (например, \"2026-05-16T09:00\") интерпретируется\n" +
			"в местном часовом поясе системы. Если пользователь говорит «завтра в 9 утра», используйте местное время.\n" +
			"Переменные окружения CC_PROJECT и CC_SESSION_KEY уже заданы.\n" +
			"\n" +
			"Необязательные флаги:\n" +
			"  --exec <command>          выполнить команду оболочки напрямую вместо --prompt\n" +
			"  --desc <text>             краткое описание\n" +
			"  --session-mode <mode>     reuse (по умолчанию) или new-per-run (новая сессия при каждом запуске)\n" +
			"  --timeout-mins <n>        максимальное время ожидания запуска в минутах (по умолчанию 30, 0 = без ограничения)\n" +
			"  --mute                    отключить все сообщения (уведомление о запуске и результат)\n" +
			"\n" +
			"Примеры:\n" +
			"  cc-connect timer add --delay 2h --prompt \"Проверь статус PR\" --desc \"Проверка PR\"\n" +
			"  cc-connect timer add --delay 30m --exec \"df -h\" --desc \"Проверка диска\"\n" +
			"  cc-connect timer add --at \"2026-05-16T09:00\" --prompt \"Напомни об утренней встрече\"\n" +
			"\n" +
			"Также можно просматривать или отменять таймеры:\n" +
			"  cc-connect timer list\n" +
			"  cc-connect timer del <timer-id>",
		LangEnglish: `### One-shot timers (timer) — ONE-TIME DELAY
When the user asks you to do something AFTER A DELAY or AT A SPECIFIC FUTURE TIME
(e.g. "两小时后帮我检查PR", "3 分钟后看下系统负载", "明天早上 9 点提醒我"),
use the Bash tool to run:

  cc-connect timer add --delay <duration> --prompt "<task description>"

IMPORTANT: do NOT use cron for one-shot delays. A cron expression like "4 19 14 6 *"
means "every year on June 14 at 19:04", not "once on this date". Cron has no built-in
"fire once" mode — use timer for any one-time / delayed request.

Duration examples: 30m, 2h, 1h30m. Or use absolute time: --at "2026-05-16T09:00"
Absolute times without timezone (e.g. "2026-05-16T09:00") are interpreted as the
system's local timezone. When the user says "明天早上9点", use local time.
Environment variables CC_PROJECT and CC_SESSION_KEY are already set.

Optional flags:
  --exec <command>          run a shell command directly instead of --prompt
  --desc <text>             short description
  --session-mode <mode>     reuse (default) or new-per-run (fresh session each run)
  --timeout-mins <n>        max wait per run in minutes (default 30, 0 = unlimited)
  --mute                    suppress all messages (start notification + result)

Examples:
  cc-connect timer add --delay 2h --prompt "Check PR status" --desc "PR check"
  cc-connect timer add --delay 30m --exec "df -h" --desc "Disk check"
  cc-connect timer add --at "2026-05-16T09:00" --prompt "Morning standup reminder"

You can also list or cancel timers:
  cc-connect timer list
  cc-connect timer del <timer-id>`,
		LangChinese: `### 一次性延时 (timer) — ONE-TIME DELAY
当用户让你在一段延时之后或在某个未来时刻做某事时
(例如"两小时后帮我检查PR"、"3 分钟后看下系统负载"、"明天早上 9 点提醒我"),
用 Bash 工具执行:

  cc-connect timer add --delay <时长> --prompt "<任务描述>"

重要:不要用 cron 跑单次延时。形如 "4 19 14 6 *" 的 cron 表达式
意思是"每年 6 月 14 日 19:04"而不是"这一天跑一次"。cron 没有内建"只跑一次"模式 ——
所有一次性 / 延时任务都用 timer。

时长示例:30m、2h、1h30m。或者用绝对时间:--at "2026-05-16T09:00"
不带时区的绝对时间(例如 "2026-05-16T09:00")按系统本地时区解释。用户说"明天早上9点"时用本地时间。
环境变量 CC_PROJECT 和 CC_SESSION_KEY 已经设置好。

可选参数:
  --exec <command>          直接跑 shell 命令而不是 --prompt
  --desc <text>             简短描述
  --session-mode <mode>     reuse(默认)或 new-per-run(每次跑用新会话)
  --timeout-mins <n>        每次最长等待分钟数(默认 30,0 = 不限)
  --mute                    静默所有消息(开始通知和结果)

示例:
  cc-connect timer add --delay 2h --prompt "检查 PR 状态" --desc "PR 检查"
  cc-connect timer add --delay 30m --exec "df -h" --desc "磁盘检查"
  cc-connect timer add --at "2026-05-16T09:00" --prompt "早会提醒"

你也可以列出或取消 timer:
  cc-connect timer list
  cc-connect timer del <timer-id>`,
	},
	MsgAgentRelayToolPrompt: {
		LangRussian: "### Обмен сообщениями между ботами\n" +
			"Чтобы обратиться к другому боту (например, задать вопрос другому ИИ-агенту), используйте:\n" +
			"\n" +
			"  cc-connect relay send --to <target_project> \"<message>\"\n" +
			"\n" +
			"ВАЖНО: <target_project> должно ТОЧНО совпадать с именем проекта в выводе команды /bind.\n" +
			"НЕ угадывайте и не изменяйте имя — используйте его в точности как показано (например, \"gemini\", а не \"gemini-bot\").\n" +
			"\n" +
			"Команда отправляет сообщение целевому боту и ожидает ответ (он выводится в stdout).\n" +
			"Беседа видна в групповом чате; каждый бот ведёт собственную сессию обмена сообщениями.\n" +
			"\n" +
			"Переменные окружения CC_PROJECT и CC_SESSION_KEY уже заданы, поэтому механизм обмена знает, какой групповой чат использовать.",
		LangEnglish: `### Bot-to-bot relay
When you need to communicate with another bot (e.g. ask another AI agent a question), use:

  cc-connect relay send --to <target_project> "<message>"

IMPORTANT: <target_project> must be the EXACT project name from the /bind command output.
Do NOT guess or modify the name — use it exactly as shown (e.g. "gemini", not "gemini-bot").

This sends a message to the target bot and waits for its response (printed to stdout).
The conversation is visible in the group chat and each bot maintains its own relay session.

Environment variables CC_PROJECT and CC_SESSION_KEY are already set, so the relay knows which group chat to use.`,
		LangChinese: `### Bot 之间转发 (relay)
当需要和另一个 bot 通信(例如向另一个 AI agent 提问)时,使用:

  cc-connect relay send --to <目标项目名> "<消息>"

重要:<目标项目名> 必须是 /bind 命令输出里的 EXACT 项目名。
不要猜测或修改名字 —— 完全照搬显示值(例如 "gemini" 而不是 "gemini-bot")。

这会把消息发给目标 bot 并等待它的回复(打印到 stdout)。
会话在群聊里可见,每个 bot 维护自己的 relay 会话。

环境变量 CC_PROJECT 和 CC_SESSION_KEY 已经设置好,relay 知道用哪个群聊。`,
	},
	MsgWorkspaceInitFailed: {
		LangEnglish: "Failed to initialize workspace: %v",
		LangRussian: "Не удалось инициализировать рабочее пространство: %v",
	},
	MsgSwitchUsage: {
		LangEnglish: "Usage: /switch <number | id_prefix | name>",
		LangRussian: "Использование: /switch <number | id_prefix | name>",
	},
	MsgShellUsage: {
		LangEnglish: "Usage: /shell [--timeout <seconds>] <command>\nExample: /shell ls -la\nExample: /shell --timeout 300 npm install",
		LangRussian: "Использование: /shell [--timeout <seconds>] <command>\nПример: /shell ls -la\nПример: /shell --timeout 300 npm install",
	},
	MsgHistoryHeader: {
		LangEnglish: "📜 History (last %d):\n\n",
		LangRussian: "📜 История (сообщений: %d):\n\n",
	},
	MsgQuietUsage: {
		LangEnglish: "Usage: /quiet [full|compact|quiet]",
		LangRussian: "Использование: /quiet [full|compact|quiet]",
	},
	MsgProviderSwitchUsage: {
		LangEnglish: "Usage: /provider switch <name>",
		LangRussian: "Использование: /provider switch <name>",
	},
	MsgProviderRemoveUsage: {
		LangEnglish: "Usage: /provider remove <name>",
		LangRussian: "Использование: /provider remove <name>",
	},
	MsgWhoamiUnknownUserID: {
		LangEnglish: "User ID: (unknown)\n",
		LangRussian: "ID пользователя: (неизвестен)\n",
	},
	MsgWhoamiChatID: {
		LangEnglish: "Chat ID: `%s`\n",
		LangRussian: "ID чата: `%s`\n",
	},
}

func (i *I18n) T(key MsgKey) string {
	i.mu.RLock()
	lang := i.currentLang()
	i.mu.RUnlock()
	if msg, ok := messages[key]; ok {
		if translated, ok := msg[lang]; ok {
			return translated
		}
		// Fallback: zh-TW → zh → en
		if lang == LangTraditionalChinese {
			if translated, ok := msg[LangChinese]; ok {
				return translated
			}
		}
		if msg[LangEnglish] != "" {
			return msg[LangEnglish]
		}
	}
	return string(key)
}

func (i *I18n) Tf(key MsgKey, args ...interface{}) string {
	template := i.T(key)
	return fmt.Sprintf(template, args...)
}

func formatDurationI18n(d time.Duration, lang Language) string {
	d = d.Round(time.Second)
	days := int(d.Hours()) / 24
	hours := int(d.Hours()) % 24
	minutes := int(d.Minutes()) % 60
	i := NewI18n(lang)
	if days > 0 {
		return i.Tf(MsgDurationDaysHoursMinutes, days, hours, minutes)
	}
	if hours > 0 {
		return i.Tf(MsgDurationHoursMinutes, hours, minutes)
	}
	return i.Tf(MsgDurationMinutes, minutes)
}
