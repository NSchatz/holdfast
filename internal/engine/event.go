package engine

import "github.com/NSchatz/holdfast/internal/event"

// The event contract and the skip and gate vocabularies are declared in internal/event, a
// leaf an observer can import without importing the engine. These are the same types and
// constants under the engine's names. A new token is declared THERE and re-exported here:
// one declared here alone has no metric series and no place in the lists below, and
// TestVocabulary_TheEngineDeclaresNoTokenOfItsOwn (internal/metrics/enginetest) refuses it.
type (
	Event    = event.Event
	Observer = event.Observer
	Progress = event.Progress
)

// The skip reasons, and the one failure reason that is a token.
const (
	SkipAlreadyTargetCodec            = event.SkipAlreadyTargetCodec
	SkipLowBitrate                    = event.SkipLowBitrate
	SkipHardlinked                    = event.SkipHardlinked
	SkipInterlaced                    = event.SkipInterlaced
	SkipDolbyVision                   = event.SkipDolbyVision
	SkipHDR10Plus                     = event.SkipHDR10Plus
	SkipIncompleteHDRMetadata         = event.SkipIncompleteHDRMetadata
	SkipExoticPixelFormat             = event.SkipExoticPixelFormat
	SkipDolbyVisionProfile7           = event.SkipDolbyVisionProfile7
	SkipDolbyVisionNoMasteringDisplay = event.SkipDolbyVisionNoMasteringDisplay
	SkipDolbyVisionFrameRate          = event.SkipDolbyVisionFrameRate
	SkipDynamicHDRToolMissing         = event.SkipDynamicHDRToolMissing
	SkipHDR10PlusUnreadable           = event.SkipHDR10PlusUnreadable
	SkipDolbyVisionConversionFailed   = event.SkipDolbyVisionConversionFailed
	SkipBetterCodecFamily             = event.SkipBetterCodecFamily
	SkipHardwareUnavailable           = event.SkipHardwareUnavailable
	SkipTargetExists                  = event.SkipTargetExists
	SkipSymlink                       = event.SkipSymlink
	SkipMultiVideoStream              = event.SkipMultiVideoStream
	SkipUnreadableStreamList          = event.SkipUnreadableStreamList
	SkipSourceDamaged                 = event.SkipSourceDamaged
	SkipUndoRetentionFailed           = event.SkipUndoRetentionFailed
	SkipNoRoom                        = event.SkipNoRoom
	SkipNoPermission                  = event.SkipNoPermission
	SkipNameTooLong                   = event.SkipNameTooLong
	SkipStorageNotAccepted            = event.SkipStorageNotAccepted
	SkipEarlierOriginalHeld           = event.SkipEarlierOriginalHeld
	SkipUndoLeftoverNotRemoved        = event.SkipUndoLeftoverNotRemoved
	SkipUndeterminedSourceHeight      = event.SkipUndeterminedSourceHeight
	SkipDownscaleUnacknowledged       = event.SkipDownscaleUnacknowledged
	SkipTelecineCadence               = event.SkipTelecineCadence
	SkipUnknownFieldOrder             = event.SkipUnknownFieldOrder
	SkipOperatorExcluded              = event.SkipOperatorExcluded
	SkipRestoredOriginal              = event.SkipRestoredOriginal
	FailUnreadable                    = event.FailUnreadable
)

// The gate vocabulary.
const (
	GateProbe             = event.GateProbe
	GateEncode            = event.GateEncode
	GateCodec             = event.GateCodec
	GateLength            = event.GateLength
	GateSize              = event.GateSize
	GateStreamParity      = event.GateStreamParity
	GateChapters          = event.GateChapters
	GateFidelity          = event.GateFidelity
	GateDecode            = event.GateDecode
	GatePlayability       = event.GatePlayability
	GateAudio             = event.GateAudio
	GateLoudness          = event.GateLoudness
	GateCrop              = event.GateCrop
	GateDolbyVisionRecord = event.GateDolbyVisionRecord
	GateDolbyVisionRPU    = event.GateDolbyVisionRPU
	GateHDR10Plus         = event.GateHDR10Plus
	GateDolbyVisionL5     = event.GateDolbyVisionL5
	GateVmafMean          = event.GateVmafMean
	GateVmafMin           = event.GateVmafMin
	GateVmafChroma        = event.GateVmafChroma
	GateVmafUnmeasured    = event.GateVmafUnmeasured
	GateSwap              = event.GateSwap
	GateOther             = event.GateOther
)

// The vocabularies as lists.
var (
	SkipVocabulary = event.SkipVocabulary
	SkipGuards     = event.SkipGuards
	GateVocabulary = event.GateVocabulary
)
