package v1alpha1

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	remediationv1alpha1 "github.com/medik8s/fence-agents-remediation/v5/api/v1alpha1"
)

// The trusted-namespace boundary (CVE-2026-133354) at admission: a
// FenceAgentsRemediation or FenceAgentsRemediationTemplate outside the
// trusted namespaces is denied. The suite wires farValidator and
// farTemplateValidator with a trust that mirrors a deployment on the "default"
// namespace; test-namespace is added to the trusted set the way the
// deployment-level env knob would.
var _ = Describe("Trusted-namespace boundary validation", func() {

	const tenantNamespace = "far-boundary-tenant-ns"
	const trustedPrefixNamespace = "openshift-workload-availability-eu"

	var trusted, foreign, waoNamespaced *remediationv1alpha1.FenceAgentsRemediation

	BeforeEach(func() {
		trusted = getTestFAR(validAgentName)
		trusted.Namespace = metav1.NamespaceDefault
		foreign = getTestFAR(validAgentName)
		foreign.Namespace = tenantNamespace
		waoNamespaced = getTestFAR(validAgentName)
		waoNamespaced.Namespace = trustedPrefixNamespace
	})

	Context("creating FenceAgentsRemediation", func() {
		It("allows create in the operator namespace", func() {
			_, err := farValidator.ValidateCreate(ctx, trusted)
			Expect(err).To(Succeed())
		})

		It("allows create in a trusted platform prefix namespace", func() {
			_, err := farValidator.ValidateCreate(ctx, waoNamespaced)
			Expect(err).To(Succeed())
		})

		It("denies create in a tenant namespace", func() {
			_, err := farValidator.ValidateCreate(ctx, foreign)
			Expect(err).To(MatchError(ContainSubstring("trusted namespaces")))
			Expect(err).To(MatchError(ContainSubstring(tenantNamespace)))
		})
	})

	Context("updating FenceAgentsRemediation", func() {
		It("denies update in a tenant namespace", func() {
			_, err := farValidator.ValidateUpdate(ctx, foreign.DeepCopy(), foreign)
			Expect(err).To(MatchError(ContainSubstring("trusted namespaces")))
		})

		It("allows update of a terminating foreign CR (finalizer cleanup exemption)", func() {
			now := metav1.Now()
			dying := foreign.DeepCopy()
			dying.DeletionTimestamp = &now
			_, err := farValidator.ValidateUpdate(ctx, dying, foreign)
			Expect(err).To(Succeed())
		})

		It("allows finalizer-removal update on a terminating CR whose Secret is gone", func() {
			// The operator strips its finalizer during deletion, and the
			// boundary Gate releases the operator's finalizer on terminating
			// foreign CRs. The Secret the spec references may already be
			// deleted at that point; rejecting the update would leave the CR
			// stuck in Terminating forever. The new object is the terminating
			// CR with the finalizer stripped - exactly the update the
			// operator and the Gate issue - and its spec still references
			// the missing Secret, so the spec-validation skip is what
			// exercises this path.
			now := metav1.Now()
			dying := foreign.DeepCopy()
			dying.DeletionTimestamp = &now
			dying.Finalizers = []string{remediationv1alpha1.FARFinalizer}
			dying.Spec.SharedSecretName = ptr.To("far-boundary-missing-secret")
			finalizerStripped := dying.DeepCopy()
			finalizerStripped.Finalizers = nil
			_, err := farValidator.ValidateUpdate(ctx, dying, finalizerStripped)
			Expect(err).To(Succeed())
		})

		It("still rejects a non-terminating update whose spec references a missing Secret", func() {
			missing := foreign.DeepCopy()
			missing.Spec.SharedSecretName = ptr.To("far-boundary-missing-secret")
			_, err := farValidator.ValidateUpdate(ctx, foreign.DeepCopy(), missing)
			Expect(err).To(MatchError(ContainSubstring("not found")))
		})
	})

	Context("creating FenceAgentsRemediationTemplate", func() {
		var trustedTmpl, foreignTmpl, waoTmpl *remediationv1alpha1.FenceAgentsRemediationTemplate

		BeforeEach(func() {
			trustedTmpl = getTestFART()
			trustedTmpl.Namespace = metav1.NamespaceDefault
			foreignTmpl = getTestFART()
			foreignTmpl.Namespace = tenantNamespace
			waoTmpl = getTestFART()
			waoTmpl.Namespace = trustedPrefixNamespace
		})

		It("allows create in the operator namespace", func() {
			_, err := farTemplateValidator.ValidateCreate(ctx, trustedTmpl)
			Expect(err).To(Succeed())
		})

		It("allows create in a trusted platform prefix namespace", func() {
			_, err := farTemplateValidator.ValidateCreate(ctx, waoTmpl)
			Expect(err).To(Succeed())
		})

		It("denies create in a tenant namespace", func() {
			_, err := farTemplateValidator.ValidateCreate(ctx, foreignTmpl)
			Expect(err).To(MatchError(ContainSubstring("trusted namespaces")))
			Expect(err).To(MatchError(ContainSubstring(tenantNamespace)))
		})

		It("allows update of a terminating foreign template (finalizer cleanup exemption)", func() {
			now := metav1.Now()
			dying := foreignTmpl.DeepCopy()
			dying.DeletionTimestamp = &now
			_, err := farTemplateValidator.ValidateUpdate(ctx, dying, foreignTmpl)
			Expect(err).To(Succeed())
		})
	})

	Context("with a misconfigured validator", func() {
		It("fails closed without a trust", func() {
			_, err := (&remediationv1alpha1.FARValidator{Client: mockValidatorClient}).ValidateCreate(ctx, getTestFAR(validAgentName))
			Expect(err).To(MatchError(ContainSubstring("fail closed")))
			_, err = (&remediationv1alpha1.FARValidator{Client: mockValidatorClient}).ValidateUpdate(ctx, getTestFAR(validAgentName), getTestFAR(validAgentName))
			Expect(err).To(MatchError(ContainSubstring("fail closed")))
			_, err = (&remediationv1alpha1.FARTemplateValidator{Client: mockValidatorClient}).ValidateCreate(ctx, getTestFART())
			Expect(err).To(MatchError(ContainSubstring("fail closed")))
			_, err = (&remediationv1alpha1.FARTemplateValidator{Client: mockValidatorClient}).ValidateUpdate(ctx, getTestFART(), getTestFART())
			Expect(err).To(MatchError(ContainSubstring("fail closed")))
		})
	})
})
