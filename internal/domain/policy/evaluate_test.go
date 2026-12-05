package policy_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Gwakko/ticket-triage/internal/domain/attachment"
	"github.com/Gwakko/ticket-triage/internal/domain/classification"
	"github.com/Gwakko/ticket-triage/internal/domain/imageanalysis"
	"github.com/Gwakko/ticket-triage/internal/domain/policy"
	"github.com/Gwakko/ticket-triage/internal/domain/resultmeta"
)

type exampleCase struct {
	name     string
	in       func(t *testing.T) policy.Input
	outcome  policy.Outcome
	reasons  []policy.ReasonCode
	priority string // "" means nil
}

func codes(c ...policy.ReasonCode) []policy.ReasonCode { return c }

func safe97() policy.AttachmentFacts {
	return facts(attachment.StateClear, imageanalysis.AdultSafe, fastImage)
}

// Table of 02 section 8: every row P-01 ... P-31 with the input and the expected output of the specification.
func TestEvaluate_Examples(t *testing.T) {
	cases := []exampleCase{
		{
			name:    "P-01 delivery reply_template order_status medium normal",
			in:      func(t *testing.T) policy.Input { return policy.Input{Fast: fast(t)} },
			outcome: policy.OutcomeAutoHandle,
		},
		{
			name:     "P-02 conf.action 0.80",
			in:       func(t *testing.T) policy.Input { return policy.Input{Fast: fast(t, conf(0.95, 0.80, 0.95))} },
			outcome:  policy.OutcomeNeedsApproval,
			reasons:  codes(policy.ReasonConfidenceBelowAuto),
			priority: "normal",
		},
		{
			name:     "P-03 conf.action 0.65",
			in:       func(t *testing.T) policy.Input { return policy.Input{Fast: fast(t, conf(0.95, 0.65, 0.95))} },
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonLowConfidence),
			priority: "normal",
		},
		// Covers: EC-22
		{
			name: "P-04 refund_request refund is_claim",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t, func(f *classification.Fields) {
					f.Category, f.Action, f.TemplateID, f.IsClaim = classification.CategoryRefundRequest,
						classification.ActionRefund, nil, true
				})}
			},
			outcome:  policy.OutcomeNeedsApproval,
			reasons:  codes(policy.ReasonActionRequiresApproval, policy.ReasonCategoryNotAuto, policy.ReasonClaim),
			priority: "high",
		},
		// Covers: EC-20
		{
			name: "P-05 legal_threat",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t, func(f *classification.Fields) { f.LegalThreat = true })}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonLegalThreat),
			priority: "critical",
		},
		{
			name: "P-06 attachment safe 0.97",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{safe97()}}
			},
			outcome: policy.OutcomeAutoHandle,
		},
		{
			name: "P-07 attachment explicit",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{
					facts(attachment.StateQuarantined, imageanalysis.AdultExplicit, fastImage)}}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonImageExplicit),
			priority: "critical",
		},
		// Covers: EC-54
		{
			name: "P-08 attachment uncertain",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{
					facts(attachment.StateRestricted, imageanalysis.AdultUncertain, fastImage)}}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonImageUncertain),
			priority: "high",
		},
		// Covers: EC-59
		{
			name: "P-09 attachment suggestive with MinorPossible",
			in: func(t *testing.T) policy.Input {
				a := facts(attachment.StateQuarantined, imageanalysis.AdultSuggestive, fastImage)
				a.MinorPossible = true
				return policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{a}}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonImageMinorIndicator, policy.ReasonImageSuggestive),
			priority: "critical",
		},
		{
			name: "P-10 ClassifyFailure llm_unavailable",
			in: func(*testing.T) policy.Input {
				return policy.Input{ClassifyFailure: failurePtr(policy.FailureLLMUnavailable)}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes("llm_unavailable"),
			priority: "normal",
		},
		// Covers: EC-77
		{
			name: "P-11 strong delivery request_info",
			in: func(t *testing.T) policy.Input {
				return policy.Input{
					Fast: fast(t),
					Strong: strong(t, func(f *classification.Fields) {
						f.Action, f.TemplateID = classification.ActionRequestInfo, nil
					}),
				}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonModelDisagreement),
			priority: "normal",
		},
		// Covers: EC-120
		{
			name: "P-12 reply_template password_reset on delivery",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t, func(f *classification.Fields) {
					f.TemplateID = tmpl(classification.TemplatePasswordReset)
				})}
			},
			outcome:  policy.OutcomeNeedsApproval,
			reasons:  codes(policy.ReasonTemplateCategoryMismatch),
			priority: "normal",
		},
		// Covers: EC-23
		{
			name: "P-13 spam close_spam",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t, func(f *classification.Fields) {
					f.Category, f.Action, f.TemplateID = classification.CategorySpam, classification.ActionCloseSpam, nil
				})}
			},
			outcome:  policy.OutcomeNeedsApproval,
			reasons:  codes(policy.ReasonActionRequiresApproval, policy.ReasonCategoryNotAuto),
			priority: "low",
		},
		// Covers: EC-16
		{
			name: "P-14 sarcasm",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t, func(f *classification.Fields) { f.Sarcasm = true })}
			},
			outcome:  policy.OutcomeNeedsApproval,
			reasons:  codes(policy.ReasonSarcasm),
			priority: "normal",
		},
		{
			name:     "P-15 InjectionHeuristic",
			in:       func(t *testing.T) policy.Input { return policy.Input{Fast: fast(t), InjectionHeuristic: true} },
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonPromptInjectionSuspected),
			priority: "high",
		},
		// Covers: EC-18
		{
			name: "P-16 primary_language de",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t, func(f *classification.Fields) { f.PrimaryLanguage = "de" })}
			},
			outcome:  policy.OutcomeNeedsApproval,
			reasons:  codes(policy.ReasonLanguageNotAuto),
			priority: "normal",
		},
		{
			name:     "P-17 TextTruncated",
			in:       func(t *testing.T) policy.Input { return policy.Input{Fast: fast(t), TextTruncated: true} },
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonTextTruncated),
			priority: "normal",
		},
		// Covers: EC-09
		{
			name: "P-18 TextEmpty, attachment safe 0.97, product_question request_info",
			in: func(t *testing.T) policy.Input {
				return policy.Input{
					Fast: fast(t, func(f *classification.Fields) {
						f.Category, f.Action, f.TemplateID = classification.CategoryProductQuery, classification.ActionRequestInfo, nil
					}),
					TextEmpty:   true,
					Attachments: []policy.AttachmentFacts{safe97()},
				}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonNoText),
			priority: "normal",
		},
		{
			name: "P-19 SanitizedFields order_refs",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t, func(f *classification.Fields) {
					f.SanitizedFields = []string{classification.FieldOrderRefs}
				})}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonOutputSanitized),
			priority: "normal",
		},
		{
			name: "P-20 attachment rejected",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{{State: attachment.StateRejected}}}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonAttachmentUnprocessable),
			priority: "normal",
		},
		{
			name: "P-21 fast importance medium, strong importance critical",
			in: func(t *testing.T) policy.Input {
				return policy.Input{
					Fast: fast(t),
					Strong: strong(t, func(f *classification.Fields) {
						f.Importance = classification.ImportanceCritical
					}),
				}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonImportanceCritical),
			priority: "high",
		},
		{
			name: "P-22 other escalate",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t, func(f *classification.Fields) {
					f.Category, f.Action, f.TemplateID = classification.CategoryOther, classification.ActionEscalate, nil
				})}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonActionRequiresHuman, policy.ReasonCategoryRequiresHuman),
			priority: "normal",
		},
		{
			name: "P-23 consistency inconsistent, attachment safe 0.97",
			in: func(t *testing.T) policy.Input {
				return policy.Input{
					Fast: fast(t, func(f *classification.Fields) {
						f.ImageTextConsistency = classification.ConsistencyInconsistent
					}),
					Attachments: []policy.AttachmentFacts{safe97()},
				}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonImageTextInconsistent),
			priority: "normal",
		},
		// Covers: EC-40
		{
			name: "P-24 attachment safe 0.97 animated",
			in: func(t *testing.T) policy.Input {
				a := facts(attachment.StateRestricted, imageanalysis.AdultSafe, fastImage)
				a.Animated = true
				return policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{a}}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonImageAnimated),
			priority: "normal",
		},
		{
			name:     "P-25 RepeatSubmission",
			in:       func(t *testing.T) policy.Input { return policy.Input{Fast: fast(t), RepeatSubmission: true} },
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonRepeatSubmission),
			priority: "high",
		},
		// Covers: EC-139
		{
			name:    "P-26 confidences 0.88 on the default route",
			in:      func(t *testing.T) policy.Input { return policy.Input{Fast: fast(t, conf(0.88, 0.88, 0.88))} },
			outcome: policy.OutcomeAutoHandle,
		},
		// Covers: EC-139
		{
			name: "P-27 confidences 0.88 on test.strict.classify",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: cls(t, strictText, resultmeta.TierFast, conf(0.88, 0.88, 0.88))}
			},
			outcome:  policy.OutcomeNeedsApproval,
			reasons:  codes(policy.ReasonConfidenceBelowAuto),
			priority: "normal",
		},
		{
			name: "P-28 route test.noauto.classify",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: cls(t, noAutoText, resultmeta.TierFast)}
			},
			outcome:  policy.OutcomeNeedsApproval,
			reasons:  codes(policy.ReasonRouteAutoDisabled),
			priority: "normal",
		},
		// Covers: EC-138
		{
			name: "P-29 route removed.classify is not in routes",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: cls(t, removedTxt, resultmeta.TierFast)}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonRouteUnknown),
			priority: "normal",
		},
		{
			name: "P-30 fast 0.88 on test.strict.classify, strong 0.88 on fake.strong.classify",
			in: func(t *testing.T) policy.Input {
				return policy.Input{
					Fast:   cls(t, strictText, resultmeta.TierFast, conf(0.88, 0.88, 0.88)),
					Strong: strong(t, conf(0.88, 0.88, 0.88)),
				}
			},
			outcome: policy.OutcomeAutoHandle,
		},
		// Covers: EC-138
		{
			name: "P-31 image level obtained by removed.image",
			in: func(t *testing.T) policy.Input {
				return policy.Input{Fast: fast(t), Attachments: []policy.AttachmentFacts{
					facts(attachment.StateClear, imageanalysis.AdultSafe, removedImg)}}
			},
			outcome:  policy.OutcomeNeedsHuman,
			reasons:  codes(policy.ReasonRouteUnknown),
			priority: "normal",
		},
	}
	require.Len(t, cases, 31)
	cfg := defaultConfig()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := policy.Evaluate(tc.in(t), cfg)
			require.Equal(t, tc.outcome, got.Outcome)
			require.ElementsMatch(t, tc.reasons, got.Reasons)
			require.True(t, slices.IsSorted(got.Reasons), "reasons are sorted by string")
			if tc.priority == "" {
				require.Nil(t, got.Priority)
				require.Empty(t, got.Reasons)
			} else {
				require.NotNil(t, got.Priority)
				require.Equal(t, policy.Priority(tc.priority), *got.Priority)
			}
		})
	}
}
