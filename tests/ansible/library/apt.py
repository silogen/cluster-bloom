#!/usr/bin/python
# -*- coding: utf-8 -*-
# Mock apt module for testing
# The test container has no python3-apt and the tests must not install packages

from ansible.module_utils.basic import AnsibleModule


def main():
    module = AnsibleModule(
        argument_spec=dict(
            name=dict(type='list', elements='str'),
            state=dict(type='str'),
            update_cache=dict(type='bool'),
            cache_valid_time=dict(type='int'),
            lock_timeout=dict(type='int'),
        ),
        supports_check_mode=True
    )
    module.exit_json(changed=True, msg='MOCK apt')


if __name__ == '__main__':
    main()
