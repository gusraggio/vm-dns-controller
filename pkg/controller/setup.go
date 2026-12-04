package controller

import (
	"github.com/gusraggio/vm-dns-controller/pkg/config"
	"github.com/gusraggio/vm-dns-controller/pkg/controller/vm"
)

var RegisterFuncList = []config.RegisterFunc{
	vm.Register,
}
