package authz

import (
	"math/bits"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCatalogueHas32PermissionsInOrder(t *testing.T) {
	all := All()
	require.Len(t, all, 32)
	require.Equal(t, AccountManage, all[28])
	require.Equal(t, ServiceAccountToken, all[29])
	require.False(t, FolderScopable(AccountManage))
	require.False(t, FolderScopable(ServiceAccountToken))
	admin, _ := Bundle("admin")
	dev, _ := Bundle("developer")
	require.True(t, admin.Has(AccountManage))
	require.True(t, admin.Has(ServiceAccountToken))
	require.False(t, dev.Has(AccountManage))
	require.False(t, dev.Has(ServiceAccountToken))
	folder := 0
	for i, p := range all {
		if FolderScopable(p) {
			folder++
			require.Less(t, i, 9)
		}
	}
	require.Equal(t, 9, folder)
	require.Equal(t, AuthzRead, all[24])
	require.Equal(t, AgentEnroll, all[25])
	require.Equal(t, AgentVolumeRead, all[26])
	require.Equal(t, AgentVolumeWrite, all[27])
	require.Equal(t, PodTemplateRead, all[30])
	require.Equal(t, PodTemplateWrite, all[31])
	require.False(t, FolderScopable(AgentEnroll))
	require.Equal(t, JobRead, all[0])
}

func TestBundles(t *testing.T) {
	v, _ := Bundle("viewer")
	d, _ := Bundle("developer")
	a, _ := Bundle("admin")
	require.ElementsMatch(t, []string{"agent.read", "agentvolume.read", "appsource.read", "job.read", "podtemplate.read", "vars.read", "webhook.read"}, v.Names())
	require.Equal(t, v, d.Intersect(v)) // developer is a superset of viewer
	require.Len(t, d.Names(), 17)
	require.True(t, v.Has(PodTemplateRead))
	require.False(t, d.Has(PodTemplateWrite))
	require.Equal(t, AllSet(), a)
	require.False(t, d.Has(AuthzRead))
	require.False(t, d.Has(AgentEnroll))
	require.False(t, v.Has(AgentEnroll))
	require.True(t, a.Has(AgentEnroll))
	require.False(t, d.Has(TokenManage))
	require.False(t, d.Has(SecretWrite))
	_, ok := Bundle("deny")
	require.False(t, ok)
}

func TestParseRejectsUnknown(t *testing.T) {
	_, ok := Parse("jobs.read")
	require.False(t, ok)
	p, ok := Parse("run.approve")
	require.True(t, ok)
	require.Equal(t, RunApprove, p)
}

func TestSetOperations(t *testing.T) {
	s := Set(0).With(RunTrigger, JobRead)
	require.True(t, s.Has(JobRead))
	require.False(t, s.Has(RunCancel))
	require.Equal(t, []string{"job.read", "run.trigger"}, s.Names())
	require.True(t, Set(0).IsEmpty())
	require.False(t, s.IsEmpty())
	require.Equal(t, s, s.Union(Set(0).With(JobRead)))
	require.Equal(t, Set(0).With(JobRead), s.Intersect(Set(0).With(JobRead, SecretWrite)))
	require.Equal(t, s, s.With(SecretWrite).FolderPart())
	require.Len(t, AllSet().FolderPart().Names(), 9)
	require.False(t, Set(0).Has(Permission("bogus")))
}

// TestCatalogueFitsInSet fails when the catalogue outgrows the Set bit width.
// Past that point With silently ignores the extra permissions (the shift
// overflows to zero), so a new permission could never be granted.
func TestCatalogueFitsInSet(t *testing.T) {
	width := bits.Len64(uint64(^Set(0)))
	require.LessOrEqual(t, len(All()), width, "catalogue has outgrown authz.Set; widen the type")
	// The last permission must be grantable and held.
	last := All()[len(All())-1]
	require.True(t, Set(0).With(last).Has(last))
	require.Len(t, AllSet().Names(), len(All()))
}
